// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package serve

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/sidecar/modelendpoint"
)

func TestResolveModelEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("valid loopback URL adds placeholders and reads host token", func(t *testing.T) {
		t.Parallel()
		cfg := Config{
			Agent:         "opencode",
			Workspace:     "memory",
			ModelEndpoint: "http://127.0.0.1:9000/model",
			Stdin:         strings.NewReader("model-host-token\n"),
		}
		got, err := cfg.resolve(t.Context())
		if err != nil {
			t.Fatalf("Config.resolve() error = %v, want nil", err)
		}
		if got.modelEndpoint != "http://127.0.0.1:9000/model" || got.hostToken != "model-host-token" {
			t.Fatalf("Config.resolve() = (modelEndpoint=%q, hostToken=%q), want (%q, %q)", got.modelEndpoint, got.hostToken, "http://127.0.0.1:9000/model", "model-host-token")
		}
		var hasGemini, hasAnthropic bool
		for _, kv := range got.env {
			if strings.HasPrefix(kv, "GEMINI_API_KEY=AIza") {
				hasGemini = true
			}
			if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=sk-ant-api03-") {
				hasAnthropic = true
			}
		}
		if !hasGemini || !hasAnthropic {
			t.Fatalf("Config.resolve() env = %v, want GEMINI_API_KEY and ANTHROPIC_API_KEY placeholders", got.env)
		}
	})

	cases := []struct {
		name string
		edit func(*Config)
		want string
	}{
		{
			name: "with local sandbox",
			edit: func(c *Config) { c.Sandbox, c.ModelEndpoint = SandboxLocal, "http://127.0.0.1:9000/model" },
			want: "--model-endpoint needs --sandbox docker",
		},
		{
			name: "invalid URL",
			edit: func(c *Config) { c.ModelEndpoint = "https://127.0.0.1:9000/model" },
			want: "invalid --model-endpoint",
		},
		{
			name: "with egress proxy",
			edit: func(c *Config) {
				c.EgressProxy = "http://127.0.0.1:8080"
				c.ModelEndpoint = "http://127.0.0.1:9000/model"
			},
			want: "--egress-proxy can't be used with --model-endpoint",
		},
		{
			name: "conflicts with inject-model-key for gemini",
			edit: func(c *Config) {
				c.ModelKeys = []string{"gemini=KEY"}
				c.ModelEndpoint = "http://127.0.0.1:9000/model"
				c.Getenv = func(string) string { return "secret" }
			},
			want: "--model-endpoint and --inject-model-key both name generativelanguage.googleapis.com",
		},
		{
			name: "conflicts with egress-middleware for anthropic",
			edit: func(c *Config) {
				c.EgressMiddleware = []string{"api.anthropic.com=http://127.0.0.1:9001"}
				c.ModelEndpoint = "http://127.0.0.1:9000/model"
			},
			want: "--model-endpoint and --egress-middleware both name api.anthropic.com",
		},
		{
			name: "conflicts with egress-inject-header for anthropic",
			edit: func(c *Config) {
				c.InjectHeaders = []string{"api.anthropic.com=X-Api-Key: env:KEY"}
				c.ModelEndpoint = "http://127.0.0.1:9000/model"
				c.Getenv = func(string) string { return "secret" }
			},
			want: "--model-endpoint and --egress-inject-header both name api.anthropic.com",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{
				Agent:     "opencode",
				Workspace: "memory",
				Stdin:     strings.NewReader("tok\n"),
			}
			tc.edit(&cfg)
			_, err := cfg.resolve(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Config.resolve() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestNewBoundaryRoutesModelEndpointOverTLS(t *testing.T) {
	t.Parallel()
	const hostToken = "boundary-model-token"

	var (
		mu   sync.Mutex
		seen []string
	)
	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req modelendpoint.Request
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		seen = append(seen, r.Header.Get(modelendpoint.HeaderProvider)+":"+req.Model+":"+r.Header.Get(modelendpoint.HeaderContext)+":"+r.Header.Get(modelendpoint.HeaderToken))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok from host"}]},"finishReason":"STOP"}]}`); err != nil {
			t.Errorf("writing host response error = %v", err)
		}
	}))
	t.Cleanup(hostSrv.Close)

	cfg := Config{
		Agent:         "opencode",
		Workspace:     "memory",
		Egress:        "allowlist",
		ModelEndpoint: hostSrv.URL + "/model",
		Stdin:         strings.NewReader(hostToken + "\n"),
	}
	set, err := cfg.resolve(t.Context())
	if err != nil {
		t.Fatalf("Config.resolve() error = %v", err)
	}
	b, proxy, mw, modelEP, err := newBoundary(set, slog.New(slog.DiscardHandler), newTurns(), nil)
	if err != nil {
		t.Fatalf("newBoundary() error = %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("Boundary.Close() error = %v", err)
		}
		if modelEP != nil {
			modelEP.CloseIdleConnections()
		}
	})
	if proxy != nil || mw != nil || modelEP == nil {
		t.Fatalf("newBoundary() proxy=%v mw=%v modelEP=%v, want only modelEP non-nil", proxy, mw, modelEP)
	}

	ep, err := b.Open("test", "ctx-77", set.credentials...)
	if err != nil {
		t.Fatalf("Boundary.Open() error = %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- ep.Serve(ln) }()
	t.Cleanup(func() {
		if err := ep.Close(); err != nil {
			t.Errorf("Endpoint.Close() error = %v", err)
		}
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Errorf("Endpoint.Serve() error = %v, want %v", err, net.ErrClosed)
		}
	})
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ep.CA()) {
		t.Fatal("CertPool.AppendCertsFromPEM() = false")
	}
	addr := ln.Addr().String()
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, target string) (net.Conn, error) {
				var d net.Dialer
				c, err := d.DialContext(ctx, "tcp", addr)
				if err != nil {
					return nil, err
				}
				if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
					return nil, errors.Join(err, c.Close())
				}
				br := bufio.NewReader(c)
				resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
				if err != nil {
					return nil, errors.Join(err, c.Close())
				}
				if resp.StatusCode != http.StatusOK {
					return nil, errors.Join(fmt.Errorf("CONNECT %s status = %d", target, resp.StatusCode), c.Close())
				}
				return &bufferedConn{Conn: c, r: br}, nil
			},
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}

	gemResp, err := client.Post("https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent", "application/json", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	if err != nil {
		t.Fatalf("POST gemini error = %v", err)
	}
	gemBody, err := io.ReadAll(gemResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(gemini) error = %v", err)
	}
	if err := gemResp.Body.Close(); err != nil {
		t.Fatalf("gemResp.Body.Close() error = %v", err)
	}
	if gemResp.StatusCode != http.StatusOK || !strings.Contains(string(gemBody), `"ok from host"`) {
		t.Fatalf("gemini response = %d %s, want 200 ok from host", gemResp.StatusCode, string(gemBody))
	}

	antResp, err := client.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST anthropic error = %v", err)
	}
	antBody, err := io.ReadAll(antResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(anthropic) error = %v", err)
	}
	if err := antResp.Body.Close(); err != nil {
		t.Fatalf("antResp.Body.Close() error = %v", err)
	}
	if antResp.StatusCode != http.StatusOK || !strings.Contains(string(antBody), `"ok from host"`) {
		t.Fatalf("anthropic response = %d %s, want 200 ok from host", antResp.StatusCode, string(antBody))
	}

	mu.Lock()
	gotSeen := append([]string(nil), seen...)
	mu.Unlock()
	wantSeen := []string{
		"gemini:gemini-2.5-flash:ctx-77:" + hostToken,
		"anthropic:claude-sonnet-4-5:ctx-77:" + hostToken,
	}
	if diff := cmp.Diff(wantSeen, gotSeen); diff != "" {
		t.Fatalf("host model endpoint calls wrong result (-want +got) diff = %s", diff)
	}
}
