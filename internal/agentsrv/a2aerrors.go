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
	"bytes"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/a2aproject/a2a-serve/internal/a2aerr"
)

// a2aProtocol is the transport of an A2A route. It decides the shape of
// the errors the route answers before a2a-go handles the request.
type a2aProtocol int

const (
	protocolJSONRPC a2aProtocol = iota
	protocolREST
)

// protocolOf returns the transport of a request to an A2A route: JSON-RPC
// is served at the root.
func protocolOf(r *http.Request) a2aProtocol {
	if r.Method == http.MethodPost && r.URL.Path == "/" {
		return protocolJSONRPC
	}
	return protocolREST
}

// writeError answers with status and an A2A error of kind, one of the
// kinds [a2aerr.WriteHTTP] takes, so that A2A clients show msg.
func (p a2aProtocol) writeError(w http.ResponseWriter, status int, kind error, msg string) {
	a2aerr.WriteHTTP(w, p == protocolJSONRPC, status, kind, msg)
}

// tooLarge answers a request body over the limit.
func (p a2aProtocol) tooLarge(w http.ResponseWriter) {
	p.writeError(w, http.StatusRequestEntityTooLarge, a2a.ErrInvalidRequest, "request body too large")
}

// busy answers a request that waited too long for the server to take it.
func (p a2aProtocol) busy(w http.ResponseWriter, err *guestBodiesBusyError) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(err.retryAfter.Seconds())))))
	p.writeError(w, http.StatusServiceUnavailable, a2a.ErrInternalError, err.Error())
}

// readBody reads the whole request body before next, so that a body over
// the limit gets 413 also without a Content-Length, which a2a-go would
// answer as a parse error. The buffer is dropped, and the original body
// closed, once next reads it to the end, closes it or starts the response,
// so a streaming turn doesn't hold it. It also refuses a ListTasks request
// for an unknown state.
func (p a2aProtocol) readBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var tooLarge *http.MaxBytesError
		var busy *guestBodiesBusyError
		switch {
		case errors.As(err, &tooLarge):
			p.tooLarge(w)
			return
		case errors.As(err, &busy):
			p.busy(w, busy)
			return
		case err != nil:
			slog.Debug("reading an A2A request body", "error", err)
			p.writeError(w, http.StatusBadRequest, a2a.ErrInvalidRequest, "reading the request body failed")
			return
		}
		if p.refuseListStatus(w, r, body) {
			return
		}
		buffered := &bufferedBody{r: bytes.NewReader(body), orig: r.Body}
		r.Body = buffered
		next.ServeHTTP(&bodyDoneWriter{ResponseWriter: w, body: buffered}, r)
	})
}

// bufferedBody serves a request body that readBody buffered.
type bufferedBody struct {
	r    *bytes.Reader
	orig io.ReadCloser
}

func (b *bufferedBody) Read(p []byte) (int, error) {
	if b.r == nil {
		return 0, io.EOF
	}
	n, err := b.r.Read(p)
	if errors.Is(err, io.EOF) {
		if err := b.Close(); err != nil {
			slog.Debug("closing an A2A request body", "error", err)
		}
	}
	return n, err
}

func (b *bufferedBody) Close() error {
	if b.r == nil {
		return nil
	}
	b.r = nil
	return b.orig.Close()
}

// bodyDoneWriter closes the request body when the handler starts the
// response. a2a-go decodes the request before it responds, and doesn't read
// the body of a subscribe request at all.
type bodyDoneWriter struct {
	http.ResponseWriter
	body *bufferedBody
}

func (w *bodyDoneWriter) WriteHeader(status int) {
	w.closeBody()
	w.ResponseWriter.WriteHeader(status)
}

func (w *bodyDoneWriter) Write(p []byte) (int, error) {
	w.closeBody()
	return w.ResponseWriter.Write(p)
}

// Flush is here because a2a-go streams only to writers that are
// [http.Flusher]s.
func (w *bodyDoneWriter) Flush() {
	w.closeBody()
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
		slog.Debug("flushing an A2A response", "error", err)
	}
}

func (w *bodyDoneWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *bodyDoneWriter) closeBody() {
	if err := w.body.Close(); err != nil {
		slog.Debug("closing an A2A request body", "error", err)
	}
}
