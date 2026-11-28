// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     <http://www.apache.org/licenses/LICENSE-2.0>
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build unix

package cli

import (
	"os"
	"syscall"
)

// restoreSignals abort a restore in progress. A closed SSH session sends
// SIGHUP, which would otherwise leave the plaintext secrets of a partial
// restore behind.
var restoreSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// hangupSignal is the signal a test sends to simulate a closed terminal.
var hangupSignal = syscall.SIGHUP
