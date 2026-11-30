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
	"net"
	"strconv"

	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/sidecar/modelendpoint"
)

func resolveModelEndpoint(cfg Config, targets map[string]string) (string, []string, error) {
	if cfg.ModelEndpoint == "" {
		return "", nil, nil
	}
	if _, _, _, err := modelendpoint.ParseURL(cfg.ModelEndpoint); err != nil {
		return "", nil, usagef("invalid --model-endpoint: %w", err)
	}
	var placeholders []string
	for _, name := range modelendpoint.Providers() {
		p, ok := egressrules.LookupProvider(name)
		if !ok {
			continue
		}
		targetKey := net.JoinHostPort(p.Host, strconv.Itoa(egressrules.HTTPSPort))
		if owner, exists := targets[targetKey]; exists {
			return "", nil, usagef("--model-endpoint and %s both name %s; give each host one", owner, p.Host)
		}
		targets[targetKey] = "--model-endpoint"
		placeholders = append(placeholders, p.KeyEnv+"="+p.Placeholder(p.KeyEnv))
	}
	return cfg.ModelEndpoint, placeholders, nil
}
