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

package modelendpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/internal/egressrules"
)

const (
	endpointHostKey      = "model-endpoint.invalid"
	dialTimeout          = 10 * time.Second
	responseHeaderTimout = 10 * time.Minute
	maxIdleConns         = 16
	maxResponseHeader    = 64 << 10
)

var supportedProviders = []string{ProviderGemini, ProviderAnthropic}

// Providers returns the model provider names intercepted by [Router].
func Providers() []string { return slices.Clone(supportedProviders) }

// ProviderHosts returns the HTTPS hosts intercepted by [Router], in provider order.
func ProviderHosts() []string {
	hosts := make([]string, 0, len(supportedProviders))
	for _, name := range supportedProviders {
		if p, ok := egressrules.LookupProvider(name); ok && p.Host != "" {
			hosts = append(hosts, p.Host)
		}
	}
	return hosts
}

// Config configures a [Router].
type Config struct {
	// URL is the host's model endpoint: http://host:port[/path] or unix:///path.
	URL string
	// Token, when non-empty, is sent in [HeaderToken] on every request to URL.
	Token string
	// Next decides connections to hosts not intercepted by the model endpoint.
	// Nil refuses them.
	Next egress.Router
	// Task returns the task that the process of key works on, or "" when
	// unknown. Nil sends no task header.
	Task func(key string) string
}

// Router is an [egress.Router] that intercepts HTTPS connections to supported
// model providers, translates their inference requests into canonical genai
// JSON posted to the host's model endpoint, and translates responses back into
// each provider's native JSON or SSE wire format.
type Router struct {
	urlHost      string
	endpointPath string
	token        string
	transport    *http.Transport
	next         egress.Router
	task         func(key string) string
	hostProvider map[string]string
}

var (
	_ egress.Router         = (*Router)(nil)
	_ egress.InterceptHosts = (*Router)(nil)
)

// ParseURL checks that raw is a valid --model-endpoint URL
// (http://host:port[/path] or unix:///path) and returns its dial network,
// address, and request path.
func ParseURL(raw string) (network, addr, endpointPath string, err error) {
	invalid := func(why string) error {
		return fmt.Errorf("invalid model endpoint URL: %s; want http://host:port[/path] or unix:///path", why)
	}
	if path, ok := strings.CutPrefix(raw, "unix://"); ok {
		if !filepath.IsAbs(path) {
			return "", "", "", invalid("the socket path isn't absolute")
		}
		return "unix", filepath.Clean(path), "/", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return "", "", "", invalid("the URL isn't http or unix")
	}
	switch {
	case parsed.User != nil:
		return "", "", "", invalid("the URL can't carry credentials")
	case parsed.RawQuery != "", parsed.Fragment != "":
		return "", "", "", invalid("the URL can't have a query or fragment")
	case parsed.Port() == "":
		return "", "", "", invalid("the URL has no port")
	}
	p := parsed.EscapedPath()
	if p == "" {
		p = "/"
	}
	return "tcp", parsed.Host, p, nil
}

// NewRouter validates cfg and returns a [Router].
func NewRouter(cfg Config) (*Router, error) {
	network, addr, endpointPath, err := ParseURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.Token != "" && !httpguts.ValidHeaderFieldValue(cfg.Token) {
		return nil, errors.New("invalid model endpoint token: has a character that a header can't carry")
	}
	urlHost := addr
	if network == "unix" {
		urlHost = endpointHostKey
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		MaxIdleConns:           maxIdleConns,
		MaxIdleConnsPerHost:    maxIdleConns,
		IdleConnTimeout:        90 * time.Second,
		ResponseHeaderTimeout:  responseHeaderTimout,
		MaxResponseHeaderBytes: maxResponseHeader,
		DisableCompression:     true,
	}
	hostProvider := make(map[string]string, len(supportedProviders))
	for _, name := range supportedProviders {
		if p, ok := egressrules.LookupProvider(name); ok && p.Host != "" {
			hostProvider[p.Host] = name
		}
	}
	return &Router{
		urlHost:      urlHost,
		endpointPath: endpointPath,
		token:        cfg.Token,
		transport:    tr,
		next:         cfg.Next,
		task:         cfg.Task,
		hostProvider: hostProvider,
	}, nil
}

// Route intercepts HTTPS connections to supported model providers and delegates
// all other connections to Next.
func (m *Router) Route(ctx context.Context, f egress.Flow) (egress.Route, error) {
	if f.Port == egressrules.HTTPSPort {
		if provider, ok := m.hostProvider[f.Host]; ok {
			if f.Key != "" && !httpguts.ValidHeaderFieldValue(f.Key) {
				return egress.Route{}, errors.New("the flow's key can't travel in a header")
			}
			return egress.HTTP(m.handle(f.Key, provider)), nil
		}
	}
	if m.next == nil {
		return egress.Refuse(http.StatusForbidden, "refused"), nil
	}
	return m.next.Route(ctx, f)
}

// Hosts implements [egress.InterceptHosts], returning the intercepted model
// provider hosts together with any hosts intercepted by Next.
func (m *Router) Hosts() []string {
	hosts := ProviderHosts()
	if ih, ok := m.next.(egress.InterceptHosts); ok {
		for _, h := range ih.Hosts() {
			if !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

// CloseIdleConnections closes idle connections to the host's model endpoint.
func (m *Router) CloseIdleConnections() { m.transport.CloseIdleConnections() }

func (m *Router) handle(contextID, provider string) func(http.RoundTripper) http.RoundTripper {
	return func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			defer closeBody(r.Body)

			switch provider {
			case ProviderGemini:
				if localResp, handled := handleGeminiLocal(r); handled {
					return localResp, nil
				}
			case ProviderAnthropic:
				if localResp, handled := handleAnthropicLocal(r); handled {
					return localResp, nil
				}
			}

			if hasContentEncoding(r.Header) {
				return providerErrorResponse(r, provider, http.StatusUnsupportedMediaType, "encoded request bodies are not supported by --model-endpoint"), nil
			}
			if r.Body == nil {
				return providerErrorResponse(r, provider, http.StatusBadRequest, "missing request body"), nil
			}
			body, err := readBounded(r.Body, MaxBody)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, errBodyTooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				return providerErrorResponse(r, provider, status, err.Error()), nil
			}

			var (
				canonical  Request
				geminiKind geminiMode
			)
			switch provider {
			case ProviderGemini:
				canonical, geminiKind, err = parseGeminiRequest(r.URL.Path, r.URL.Query(), body)
			case ProviderAnthropic:
				canonical, err = parseAnthropicRequest(body)
			default:
				return providerErrorResponse(r, provider, http.StatusBadGateway, "unsupported model provider"), nil
			}
			if err != nil {
				return providerErrorResponse(r, provider, http.StatusBadRequest, err.Error()), nil
			}

			payload, err := json.Marshal(canonical)
			if err != nil {
				return providerErrorResponse(r, provider, http.StatusInternalServerError, "encoding canonical model request: "+err.Error()), nil
			}

			out, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+m.urlHost+m.endpointPath, bytes.NewReader(payload))
			if err != nil {
				return providerErrorResponse(r, provider, http.StatusInternalServerError, "building model endpoint request: "+err.Error()), nil
			}
			out.ContentLength = int64(len(payload))
			out.Header.Set("Content-Type", "application/json")
			if canonical.Stream {
				out.Header.Set("Accept", "text/event-stream, application/json")
			} else {
				out.Header.Set("Accept", "application/json")
			}
			out.Header.Set(HeaderProvider, provider)
			if contextID != "" {
				out.Header.Set(HeaderContext, contextID)
			}
			if m.task != nil {
				if task := m.task(contextID); task != "" && httpguts.ValidHeaderFieldValue(task) {
					out.Header.Set(HeaderTask, task)
				}
			}
			if m.token != "" {
				out.Header.Set(HeaderToken, m.token)
			}

			hostResp, err := m.transport.RoundTrip(out)
			if err != nil {
				slog.Warn("calling the host's model endpoint", "provider", provider, "context", contextID, "error", err)
				return providerErrorResponse(r, provider, http.StatusBadGateway, "model endpoint unreachable"), nil
			}

			switch provider {
			case ProviderGemini:
				return translateGeminiResponse(r, hostResp, geminiKind), nil
			case ProviderAnthropic:
				return translateAnthropicResponse(r, hostResp, canonical.Model, canonical.Stream), nil
			default:
				closeBody(hostResp.Body)
				return providerErrorResponse(r, provider, http.StatusBadGateway, "unsupported model provider"), nil
			}
		})
	}
}

var errBodyTooLarge = errors.New("model request or response body exceeds maximum size")

func hasContentEncoding(h http.Header) bool {
	for _, v := range h.Values("Content-Encoding") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func readBounded(r io.Reader, limit int) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func parseJSONObject(body []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("expected JSON object body")
	}
	out := make(map[string]json.RawMessage)
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func providerErrorResponse(r *http.Request, provider string, status int, msg string) *http.Response {
	if provider == ProviderAnthropic {
		return anthropicErrorResponse(r, status, msg)
	}
	return geminiErrorResponse(r, status, msg)
}

func jsonResponse(r *http.Request, status int, v any) *http.Response {
	data, err := json.Marshal(v)
	if err != nil {
		return bytesResponse(r, http.StatusInternalServerError, "text/plain; charset=utf-8", []byte("encoding response failed\n"))
	}
	return bytesResponse(r, status, "application/json", data)
}

func bytesResponse(r *http.Request, status int, contentType string, body []byte) *http.Response {
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {contentType}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}
}

func streamResponse(r *http.Request, status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {contentType}},
		Body:          body,
		ContentLength: -1,
		Request:       r,
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
