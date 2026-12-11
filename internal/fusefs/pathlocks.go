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

//go:build linux

package fusefs

import (
	"slices"
	"strings"
	"sync"
	"syscall"
)

// pathLocks locks paths of the tree with the entries under them. A lock
// conflicts with an exclusive lock of the same path, of a directory above
// it or of an entry under it. Shared locks don't conflict.
type pathLocks struct {
	mu   sync.Mutex
	held []*pathLock
	// freed is closed when a lock is released.
	freed chan struct{}
}

type pathLock struct {
	paths     []string
	exclusive bool
}

// lock waits until no held lock conflicts with paths, locks them and
// returns the function that releases them.
func (l *pathLocks) lock(paths []string, exclusive bool) func() {
	own := &pathLock{paths: paths, exclusive: exclusive}
	l.mu.Lock()
	for slices.ContainsFunc(l.held, own.conflicts) {
		if l.freed == nil {
			l.freed = make(chan struct{})
		}
		freed := l.freed
		l.mu.Unlock()
		<-freed
		l.mu.Lock()
	}
	l.held = append(l.held, own)
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.held = slices.DeleteFunc(l.held, func(o *pathLock) bool { return o == own })
		if l.freed != nil {
			close(l.freed)
			l.freed = nil
		}
	}
}

func (a *pathLock) conflicts(b *pathLock) bool {
	if !a.exclusive && !b.exclusive {
		return false
	}
	for _, p := range a.paths {
		for _, q := range b.paths {
			if overlap(p, q) {
				return true
			}
		}
	}
	return false
}

// overlap reports whether p and q are the same path, or one is under the
// other.
func overlap(p, q string) bool {
	return p == q || p == "." || q == "." || strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/")
}

// lockPaths locks the paths that resolve returns, and resolves them again
// once it holds them, since a rename can move them while it waits. It
// returns the paths and the function that releases them.
func (m *mountState) lockPaths(exclusive bool, resolve func() ([]string, syscall.Errno)) ([]string, func(), syscall.Errno) {
	for {
		paths, e := resolve()
		if e != 0 {
			return nil, nil, e
		}
		unlock := m.locks.lock(paths, exclusive)
		again, e := resolve()
		if e != 0 {
			unlock()
			return nil, nil, e
		}
		if slices.Equal(paths, again) {
			return paths, unlock, 0
		}
		unlock()
	}
}
