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
	"errors"
	"testing"
	"time"
)

func TestGuestFilesTake(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// held are the bytes guests hold before the take.
		held     map[string]int64
		n        int64
		wantErr  bool
		maxDelay time.Duration
	}{
		{name: "room left", held: map[string]int64{"a": 30}, n: 20, maxDelay: time.Second},
		{name: "over the guest's part", held: map[string]int64{"a": 40}, n: 20, wantErr: true, maxDelay: time.Second},
		{name: "full while the guest holds bytes", held: map[string]int64{"a": 10, "b": 50, "c": 40}, n: 10, wantErr: true, maxDelay: time.Second},
		{name: "full while the guest holds nothing", held: map[string]int64{"b": 50, "c": 50}, n: 10, wantErr: true, maxDelay: 5 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGuestFiles(100, 50, 2*time.Second)
			for guest, n := range tc.held {
				if _, err := g.take(t.Context(), guest, n); err != nil {
					t.Fatalf("GuestFiles.take(%s, %d) error = %v", guest, n, err)
				}
			}
			start := time.Now()

			release, err := g.take(t.Context(), "a", tc.n)

			if (err != nil) != tc.wantErr {
				t.Fatalf("GuestFiles.take() error = %v, want error %v", err, tc.wantErr)
			}
			if err != nil && !errors.Is(err, errGuestFilesFull) {
				t.Fatalf("GuestFiles.take() error = %v, want %v", err, errGuestFilesFull)
			}
			if d := time.Since(start); d > tc.maxDelay {
				t.Fatalf("GuestFiles.take() returned after %v, want within %v", d, tc.maxDelay)
			}
			if release != nil {
				release()
			}
		})
	}
}
