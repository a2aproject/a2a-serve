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

package front

import (
	"net/http"
	"time"

	"github.com/a2aproject/a2a-serve/internal/jsonhttp"
)

// NewAt is [New] with the clock of its rate limits.
func NewAt(info any, routes Routes, ctl, signIn http.Handler, now func() time.Time) *Front {
	return newFront(info, routes, ctl, signIn, now, jsonhttp.UnauthenticatedReadTimeout)
}

// NewWithEnrollRead is [New] with the time an enrollment's body may take.
func NewWithEnrollRead(info any, routes Routes, ctl, signIn http.Handler, enrollRead time.Duration) *Front {
	return newFront(info, routes, ctl, signIn, time.Now, enrollRead)
}
