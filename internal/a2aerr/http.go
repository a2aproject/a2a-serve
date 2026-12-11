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

package a2aerr

import (
	"net/http"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/errordetails"

	"github.com/a2aproject/a2a-serve/internal/jsonhttp"
)

// httpCodes are the JSON-RPC code and the google.rpc.Status name of the
// errors that A2A routes answer before a2a-go handles a request, as a2a-go
// maps them.
var httpCodes = map[error]struct {
	jsonrpc int
	status  string
}{
	a2a.ErrUnauthenticated: {jsonrpc: -31401, status: "UNAUTHENTICATED"},
	a2a.ErrUnauthorized:    {jsonrpc: -31403, status: "PERMISSION_DENIED"},
	a2a.ErrInvalidRequest:  {jsonrpc: -32600, status: "INVALID_ARGUMENT"},
	a2a.ErrInvalidParams:   {jsonrpc: -32602, status: "INVALID_ARGUMENT"},
	a2a.ErrInternalError:   {jsonrpc: -32603, status: "INTERNAL"},
}

// RPCErrorResponse is a JSON-RPC error response.
type RPCErrorResponse struct {
	JSONRPC string   `json:"jsonrpc"`
	ID      any      `json:"id"`
	Error   RPCError `json:"error"`
}

// RPCError is the error of a [RPCErrorResponse].
type RPCError struct {
	Code    int                   `json:"code"`
	Message string                `json:"message"`
	Data    []*errordetails.Typed `json:"data"`
}

type restErrorResponse struct {
	Error restError `json:"error"`
}

type restError struct {
	Code    int                   `json:"code"`
	Status  string                `json:"status"`
	Message string                `json:"message"`
	Details []*errordetails.Typed `json:"details"`
}

// WriteHTTP answers with status and an A2A error of kind, one of
// [a2a.ErrUnauthenticated], [a2a.ErrUnauthorized], [a2a.ErrInvalidRequest],
// [a2a.ErrInvalidParams] and [a2a.ErrInternalError], in the shape of the
// JSON-RPC transport if jsonrpc is set and of the REST transport otherwise,
// so that A2A clients show msg.
func WriteHTTP(w http.ResponseWriter, jsonrpc bool, status int, kind error, msg string) {
	WriteRPC(w, jsonrpc, status, nil, kind, msg)
}

// WriteRPC is [WriteHTTP] for a request whose JSON-RPC ID is known.
func WriteRPC(w http.ResponseWriter, jsonrpc bool, status int, id any, kind error, msg string) {
	codes := httpCodes[kind]
	info := []*errordetails.Typed{errordetails.NewErrorInfo(a2a.ErrorReason(kind), a2a.ProtocolDomain, nil)}
	if jsonrpc {
		jsonhttp.Write(w, status, RPCErrorResponse{JSONRPC: "2.0", ID: id, Error: RPCError{Code: codes.jsonrpc, Message: msg, Data: info}})
		return
	}
	jsonhttp.Write(w, status, restErrorResponse{Error: restError{Code: status, Status: codes.status, Message: msg, Details: info}})
}
