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

package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"

	"github.com/a2aproject/a2a-serve/internal/output"
	"github.com/a2aproject/a2a-serve/internal/relay/control"
)

func TestRestartRelayUpToDateJSON(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	cfg := &globalConfig{Printer: output.NewPrinter(&out, output.ModeJson)}
	b := relayBackends[0]
	before := &control.Status{PID: 7, Versions: b.pinned()}

	if err := restartRelay(&cobra.Command{}, cfg, nil, before, b, time.Second); err != nil {
		t.Fatalf("restartRelay() error = %v", err)
	}

	var got control.Versions
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) error = %v", out.String(), err)
	}
	if diff := cmp.Diff(b.pinned(), got); diff != "" {
		t.Fatalf("restartRelay() wrong result (-want +got) diff = %s", diff)
	}
}
