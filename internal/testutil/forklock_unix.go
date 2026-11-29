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

//go:build unix

package testutil

import "syscall"

// lockForks keeps forks out of the window where an executable is written but
// not yet closed. A child forked in that window keeps the descriptor until it
// execs, and running the file then fails with ETXTBSY (golang.org/issue/22315).
func lockForks() { syscall.ForkLock.RLock() }

// unlockForks ends the window lockForks started.
func unlockForks() { syscall.ForkLock.RUnlock() }
