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

//go:build !unix

package testutil

// lockForks is a no-op: a platform without fork cannot hit the ETXTBSY window
// that syscall.ForkLock guards on unix (golang.org/issue/22315).
func lockForks() {}

// unlockForks is the pair of [lockForks], which locks nothing here.
func unlockForks() {}
