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

package agentdir

import (
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func newRuntime(t *testing.T, cfg *Config) (*Runtime, Dir) {
	t.Helper()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := d.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}
	return NewRuntime(d, cfg.Clone(), Secrets{}), d
}

func TestRuntimeUpdateKeepsChangesWaitingForRestart(t *testing.T) {
	t.Parallel()
	rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode"})
	if err := d.UpdateConfig(func(c *Config) error { c.Harness = "claude"; return nil }); err != nil {
		t.Fatalf("UpdateConfig() error = %v", err)
	}

	if err := rt.Update(func(c *Config) error { c.Description = "reviews code"; return nil }); err != nil {
		t.Fatalf("Runtime.Update() error = %v", err)
	}

	saved, err := d.ReadConfig()
	if err != nil {
		t.Fatalf("ReadConfig() error = %v", err)
	}
	cur := rt.Config()
	want := [][2]string{{"claude", "reviews code"}, {"opencode", "reviews code"}}
	if diff := cmp.Diff(want, [][2]string{{saved.Harness, saved.Description}, {cur.Harness, cur.Description}}); diff != "" {
		t.Fatalf("Runtime.Update() wrong saved and running config (-want +got) diff = %s", diff)
	}
}

func TestRuntimeUpdateKeepsUnparsableConfigFile(t *testing.T) {
	t.Parallel()
	rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode"})
	broken := []byte("name: [unterminated\n")
	if err := os.WriteFile(d.ConfigPath(), broken, 0o644); err != nil {
		t.Fatal(err)
	}

	err := rt.Update(func(c *Config) error {
		c.Description = "changed"
		return nil
	})

	if err == nil {
		t.Fatalf("Runtime.Update() error = nil, want a parse error")
	}
	got, readErr := os.ReadFile(d.ConfigPath())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if diff := cmp.Diff(string(broken), string(got)); diff != "" {
		t.Fatalf("Runtime.Update() overwrote config.yaml (-want +got) diff = %s", diff)
	}
	if got := rt.Config().Description; got == "changed" {
		t.Fatalf("Runtime.Update() applied the change to the running config despite the error")
	}
}

func TestRuntimeWritesWaitForConfigLock(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		write func(*Runtime) error
	}{
		{name: "Update", write: func(rt *Runtime) error {
			return rt.Update(func(c *Config) error { c.Description = "changed"; return nil })
		}},
		{name: "SaveSecrets", write: func(rt *Runtime) error { return rt.SaveSecrets(Secrets{"TOKEN": "1"}) }},
		{name: "ReplaceSecret", write: func(rt *Runtime) error { return rt.ReplaceSecret("TOKEN", "2") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode"})
			locked := make(chan struct{})
			unlock := make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- d.LockConfig(func() error {
					close(locked)
					<-unlock
					return nil
				})
			}()
			<-locked
			done := make(chan error, 1)
			go func() { done <- tc.write(rt) }()

			select {
			case err := <-done:
				t.Fatalf("Runtime.%s() returned while the config was locked, error = %v", tc.name, err)
			case <-time.After(200 * time.Millisecond):
			}
			close(unlock)
			if err := <-holderDone; err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("Runtime.%s() error = %v", tc.name, err)
			}
		})
	}
}

func TestRuntimeReloadAppliesOnlyLiveSettings(t *testing.T) {
	t.Parallel()
	rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode"})
	if err := d.UpdateConfig(func(c *Config) error {
		c.Description, c.Harness = "reviews code", "claude"
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig() error = %v", err)
	}

	if err := rt.Reload(); err != nil {
		t.Fatalf("Runtime.Reload() error = %v", err)
	}

	cur := rt.Config()
	if diff := cmp.Diff([2]string{"reviews code", "opencode"}, [2]string{cur.Description, cur.Harness}); diff != "" {
		t.Fatalf("Runtime.Reload() wrong running config (-want +got) diff = %s", diff)
	}
}

func TestRuntimeSaveSecrets(t *testing.T) {
	t.Parallel()
	rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode"})
	if err := d.SaveSecrets(Secrets{"SAVED": "1"}); err != nil {
		t.Fatalf("SaveSecrets() error = %v", err)
	}

	if err := rt.SaveSecrets(Secrets{"TOKEN": "2"}); err != nil {
		t.Fatalf("Runtime.SaveSecrets() error = %v", err)
	}

	if diff := cmp.Diff(Secrets{"SAVED": "1", "TOKEN": "2"}, rt.Secrets()); diff != "" {
		t.Fatalf("Runtime.Secrets() wrong result (-want +got) diff = %s", diff)
	}
}

func TestRuntimeConcurrentReplaceSecretKeepsFileAndMemoryEqual(t *testing.T) {
	t.Parallel()
	for range 50 {
		rt, _ := newRuntime(t, &Config{Name: "coder"})
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				if err := rt.ReplaceSecret("TOKEN", strconv.Itoa(i)); err != nil {
					t.Errorf("Runtime.ReplaceSecret() error = %v", err)
				}
			})
		}
		wg.Wait()

		saved, err := rt.SavedSecrets()
		if err != nil {
			t.Fatalf("Runtime.SavedSecrets() error = %v", err)
		}
		if got, want := rt.Secrets()["TOKEN"], saved["TOKEN"]; got != want {
			t.Fatalf("Runtime.Secrets()[TOKEN] = %q, want %q from the secrets file", got, want)
		}
	}
}

func TestRuntimePendingSecrets(t *testing.T) {
	t.Parallel()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	cfg := &Config{Name: "coder", Harness: "opencode", Secrets: []string{"API_KEY", "OTHER_KEY"}}
	if err := d.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}
	running := Secrets{"API_KEY": "old", "OTHER_KEY": "same", "TELEGRAM_TOKEN": "old"}
	if err := d.SaveSecrets(Secrets{"API_KEY": "new", "OTHER_KEY": "same", "TELEGRAM_TOKEN": "new", SecretTailscaleKey: "tskey"}); err != nil {
		t.Fatalf("SaveSecrets() error = %v", err)
	}
	rt := NewRuntime(d, cfg.Clone(), running)
	if err := rt.SaveSecrets(Secrets{"TELEGRAM_TOKEN": "newer"}); err != nil {
		t.Fatalf("Runtime.SaveSecrets() error = %v", err)
	}

	got, err := rt.PendingSecrets()

	if err != nil {
		t.Fatalf("Runtime.PendingSecrets() error = %v", err)
	}
	if diff := cmp.Diff([]string{"API_KEY", SecretTailscaleKey}, got); diff != "" {
		t.Fatalf("Runtime.PendingSecrets() wrong result (-want +got) diff = %s", diff)
	}
}

func TestRuntimeFailedUpdateKeepsRunningMessengers(t *testing.T) {
	t.Parallel()
	email := &EmailConfig{Address: "agent@example.com"}
	rt, d := newRuntime(t, &Config{Name: "coder", Harness: "opencode", Messengers: MessengersConfig{Email: email}})
	if err := os.WriteFile(d.ConfigPath(), []byte("name: [unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := rt.Update(func(c *Config) error {
		c.Messengers.Email.Address = "other@example.com"
		return nil
	})

	if err == nil {
		t.Fatalf("Runtime.Update() error = nil, want a parse error")
	}
	if got := rt.Config().Messengers.Email.Address; got != "agent@example.com" {
		t.Fatalf("Runtime.Config().Messengers.Email.Address = %q, want %q", got, "agent@example.com")
	}
}

func TestRuntimeConfigReturnsDeepCopy(t *testing.T) {
	t.Parallel()
	rt, _ := newRuntime(t, &Config{
		Name:       "coder",
		Harness:    "opencode",
		Mounts:     []string{"/src"},
		Messengers: MessengersConfig{Telegram: &TelegramConfig{Token: "tg"}},
		Approvals:  ApprovalsConfig{RemovedApprovers: []string{"owner"}},
	})

	c := rt.Config()
	c.Mounts[0] = "/other"
	c.Messengers.Telegram.Token = "changed"
	c.Approvals.RemovedApprovers[0] = "changed"

	got := rt.Config()
	want := [3]string{"/src", "tg", "owner"}
	if diff := cmp.Diff(want, [3]string{got.Mounts[0], got.Messengers.Telegram.Token, got.Approvals.RemovedApprovers[0]}); diff != "" {
		t.Fatalf("Runtime.Config() shares state with the running config (-want +got) diff = %s", diff)
	}
}
