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

package fsys

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// wireOpen is the answer to POST /open.
type wireOpen struct {
	Handle string `json:"handle"`
}

// newPinID returns an unguessable handle for an open file.
func newPinID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (h *handler) openPinned(w http.ResponseWriter, r *http.Request) {
	p, ok := pathParam(w, r, "open")
	if !ok {
		return
	}
	info, err := h.fs.Stat(r.Context(), p)
	if err != nil {
		fail(w, "open", p, err)
		return
	}
	if !info.Mode.IsRegular() {
		fail(w, "open", p, fmt.Errorf("%w: not a regular file", fs.ErrInvalid))
		return
	}
	f, err := OpenPinned(r.Context(), h.fs, p)
	if err != nil {
		fail(w, "open", p, err)
		return
	}
	id, err := newPinID()
	if err != nil {
		fail(w, "open", p, errors.Join(err, f.Close()))
		return
	}
	h.pinMu.Lock()
	h.pins[id] = f
	h.pinMu.Unlock()
	reply(w, http.StatusOK, wireOpen{Handle: id})
}

// pinned returns the open file of the request's handle. remove takes it out
// of the map, so that DELETE /open can close it after unlocking.
func (h *handler) pinned(w http.ResponseWriter, r *http.Request, op string, remove bool) (PinnedFile, bool) {
	handle := r.URL.Query().Get("handle")
	if handle == "" || len(handle) > 64 {
		fail(w, op, "", &fs.PathError{Op: op, Err: fmt.Errorf("%w: missing or malformed handle", fs.ErrInvalid)})
		return nil, false
	}
	h.pinMu.Lock()
	f, ok := h.pins[handle]
	if ok && remove {
		delete(h.pins, handle)
	}
	h.pinMu.Unlock()
	if !ok {
		fail(w, op, "", &fs.PathError{Op: op, Err: fs.ErrNotExist})
		return nil, false
	}
	return f, true
}

func (h *handler) readPinned(w http.ResponseWriter, r *http.Request) {
	f, ok := h.pinned(w, r, "open", false)
	if !ok {
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		fail(w, "open", "", &fs.PathError{Op: "open", Err: fmt.Errorf("%w: bad offset", fs.ErrInvalid)})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, io.NewSectionReader(f, offset, math.MaxInt64-offset)); err != nil {
		slog.Debug("sending an open file of the file server", "error", err)
	}
}

func (h *handler) closePinned(w http.ResponseWriter, r *http.Request) {
	f, ok := h.pinned(w, r, "open", true)
	if !ok {
		return
	}
	if err := f.Close(); err != nil {
		fail(w, "open", "", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var (
	_ PinnedOpener = (*client)(nil)
	_ PinnedFile   = (*clientPinned)(nil)
)

// OpenPinned implements [PinnedOpener] by opening a file on the file server
// and keeping the handle the server gives it. Reads at any offset use that
// handle, so they see the version the file had when it was opened.
func (c *client) OpenPinned(ctx context.Context, p string) (PinnedFile, error) {
	if err := checkWirePath("open", p); err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "open", p, http.MethodPost, "/open", pathQuery(p), nil, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var w wireOpen
	if err := decode("open", p, resp, maxInfoJSON, &w); err != nil {
		return nil, err
	}
	if w.Handle == "" {
		return nil, &fs.PathError{Op: "open", Path: p, Err: errors.New("the file server returned no handle")}
	}
	return &clientPinned{c: c, ctx: context.WithoutCancel(ctx), path: p, handle: w.Handle}, nil
}

// clientPinned is a file of a file server open at a version. It streams
// sequential reads over one answer, and asks for another offset over a new
// answer when a read moves. The server's handle keeps the version for all of
// them.
type clientPinned struct {
	c      *client
	ctx    context.Context
	path   string
	handle string

	mu     sync.Mutex
	rc     io.ReadCloser
	pos    int64
	eof    bool
	closed bool
}

func (f *clientPinned) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &fs.PathError{Op: "read", Path: f.path, Err: fmt.Errorf("%w: negative offset", fs.ErrInvalid)}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, &fs.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.eof && off >= f.pos {
		return 0, io.EOF
	}
	if f.rc != nil && (f.pos != off || f.eof) {
		f.closeStreamLocked()
	}
	if f.rc == nil {
		q := url.Values{"handle": {f.handle}, "offset": {strconv.FormatInt(off, 10)}}
		resp, err := f.c.do(f.ctx, "open", f.path, http.MethodGet, "/open", q, nil, nil, http.StatusOK)
		if err != nil {
			return 0, err
		}
		f.rc, f.pos, f.eof = resp.Body, off, false
	}
	n := 0
	for n < len(p) {
		m, err := f.rc.Read(p[n:])
		f.pos += int64(m)
		n += m
		if err != nil {
			if errors.Is(err, io.EOF) {
				f.eof = true
				if n < len(p) {
					return n, io.EOF
				}
				return n, nil
			}
			f.closeStreamLocked()
			if n > 0 {
				return n, err
			}
			return 0, &fs.PathError{Op: "read", Path: f.path, Err: err}
		}
	}
	return n, nil
}

func (f *clientPinned) closeStreamLocked() {
	if f.rc == nil {
		return
	}
	if _, err := io.CopyN(io.Discard, f.rc, 4<<10); err != nil && !errors.Is(err, io.EOF) {
		slog.Debug("draining an answer of the file server", "error", err)
	}
	if err := f.rc.Close(); err != nil {
		slog.Debug("closing an answer of the file server", "error", err)
	}
	f.rc = nil
	f.eof = false
}

func (f *clientPinned) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.closeStreamLocked()
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	q := url.Values{"handle": {f.handle}}
	resp, err := f.c.do(ctx, "open", f.path, http.MethodDelete, "/open", q, nil, nil, http.StatusNoContent)
	if err != nil {
		return err
	}
	closeBody(resp)
	return nil
}
