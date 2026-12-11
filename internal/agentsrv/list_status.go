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

package agentsrv

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/a2aproject/a2a-serve/internal/a2aerr"
)

// refuseListStatus answers a ListTasks request with body that filters by a
// state A2A doesn't define, and reports whether it did. a2a-go reads an
// unknown state as no filter, which would list every task.
func (p a2aProtocol) refuseListStatus(w http.ResponseWriter, r *http.Request, body []byte) bool {
	status, id, ok := listStatus(p, r, body)
	if !ok || knownTaskState(status) {
		return false
	}
	a2aerr.WriteRPC(w, p == protocolJSONRPC, http.StatusBadRequest, id, a2a.ErrInvalidParams, fmt.Sprintf("unknown task state %q", status))
	return true
}

// listStatus returns the state that a ListTasks request filters by, and
// the ID of a JSON-RPC request. ok is false for other requests.
func listStatus(p a2aProtocol, r *http.Request, body []byte) (status string, id any, ok bool) {
	if p == protocolREST {
		if r.Method != http.MethodGet || r.URL.Path != "/tasks" {
			return "", nil, false
		}
		return r.URL.Query().Get("status"), nil, true
	}
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
		Params struct {
			Status any `json:"status"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil || req.Method != "ListTasks" {
		return "", nil, false
	}
	s, isString := req.Params.Status.(string)
	return s, req.ID, isString
}

// knownTaskState reports whether s names a task state, or no state.
func knownTaskState(s string) bool {
	return s == "" || s == a2a.TaskStateUnspecified.String() || a2a.TaskStateFromString(s) != a2a.TaskStateUnspecified
}
