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

package modelendpoint

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

var (
	errSSEEventTooLarge    = errors.New("SSE event exceeds maximum size")
	errSSEResponseTooLarge = errors.New("SSE response exceeds maximum size")
)

// readSSEEvent reads the next non-empty SSE event's concatenated data payload.
// It returns ok=false on EOF when no data was accumulated.
func readSSEEvent(br *bufio.Reader, maxBytes int) (data string, ok bool, err error) {
	var dataLines []string
	total := 0
	for {
		line, readErr := readLineBounded(br, maxBytes-total)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return "", false, readErr
		}
		if errors.Is(readErr, io.EOF) && len(line) == 0 {
			if len(dataLines) > 0 {
				return strings.Join(dataLines, "\n"), true, nil
			}
			return "", false, nil
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			if len(dataLines) > 0 {
				return strings.Join(dataLines, "\n"), true, nil
			}
			if errors.Is(readErr, io.EOF) {
				return "", false, nil
			}
			continue
		}
		if payload, isData := bytes.CutPrefix(trimmed, []byte("data:")); isData {
			if len(payload) > 0 && payload[0] == ' ' {
				payload = payload[1:]
			}
			total += len(payload)
			if total > maxBytes {
				return "", false, errSSEEventTooLarge
			}
			dataLines = append(dataLines, string(payload))
		}
		if errors.Is(readErr, io.EOF) {
			if len(dataLines) > 0 {
				return strings.Join(dataLines, "\n"), true, nil
			}
			return "", false, nil
		}
	}
}

func readLineBounded(br *bufio.Reader, limit int) ([]byte, error) {
	if limit <= 0 {
		return nil, errSSEEventTooLarge
	}
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		out = append(out, frag...)
		if len(out) > limit {
			return nil, errSSEEventTooLarge
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return out, err
	}
}
