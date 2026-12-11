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

package chat

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

const (
	// MaxGuestFiles is how many bytes of attachments the messages of guests
	// hold at once across messengers, from their download until their turn
	// ends.
	MaxGuestFiles = 64 << 20
	// MaxGuestFilesPerGuest is the part of MaxGuestFiles that one guest's
	// messages may hold.
	MaxGuestFilesPerGuest = 32 << 20
	// GuestFilesWait is how long a guest's message waits for the attachments
	// of others to make room.
	GuestFilesWait = 30 * time.Second
)

var (
	errGuestFilesBusy     = errors.New("guest files busy")
	errGuestFilesOwn      = errors.New("guest's own files over the limit")
	errGuestFilesTooLarge = errors.New("guest's message files over the limit")
)

// GuestFiles limits the bytes of attachments that the messages of guests
// hold while they wait for and run their turns. Messengers download
// attachments before the turn, so without it guests could make the server
// hold any number of them.
type GuestFiles struct {
	sem      *semaphore.Weighted
	perGuest int64
	wait     time.Duration

	mu sync.Mutex
	// held are the bytes each guest holds. Guests holding none are left
	// out.
	held map[string]int64
}

// NewGuestFiles returns a budget of size bytes in all and perGuest bytes
// for each guest, for which a message waits up to wait.
func NewGuestFiles(size, perGuest int64, wait time.Duration) *GuestFiles {
	return &GuestFiles{sem: semaphore.NewWeighted(size), perGuest: perGuest, wait: wait, held: map[string]int64{}}
}

// take charges n bytes to guest, and returns the function that gives them
// back. It fails at once with errGuestFilesTooLarge if n is over a guest's
// part, and with errGuestFilesOwn if guest's messages would hold more than
// their part; and with errGuestFilesBusy if others' don't make room in time.
func (g *GuestFiles) take(ctx context.Context, guest string, n int64) (func(), error) {
	if n == 0 {
		return func() {}, nil
	}
	if n > g.perGuest {
		return nil, errGuestFilesTooLarge
	}
	g.mu.Lock()
	if g.held[guest]+n > g.perGuest {
		g.mu.Unlock()
		return nil, errGuestFilesOwn
	}
	g.held[guest] += n
	g.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, g.wait)
	defer cancel()
	if err := g.sem.Acquire(ctx, n); err != nil {
		g.forget(guest, n)
		return nil, errGuestFilesBusy
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.sem.Release(n)
			g.forget(guest, n)
		})
	}, nil
}

func (g *GuestFiles) forget(guest string, n int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[guest] -= n; g.held[guest] <= 0 {
		delete(g.held, guest)
	}
}
