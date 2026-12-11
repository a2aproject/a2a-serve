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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var geminiModelPathRE = regexp.MustCompile(`^v1(?:beta)?/models/([^/:]+):(generateContent|streamGenerateContent)$`)

var geminiConfigFields = []string{
	"systemInstruction",
	"tools",
	"toolConfig",
	"safetySettings",
	"cachedContent",
	"labels",
}

type geminiMode int

const (
	geminiModeJSON geminiMode = iota
	geminiModeSSE
	geminiModeArray
)

func handleGeminiLocal(r *http.Request) (*http.Response, bool) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if r.Method == http.MethodGet && (path == "v1/models" || path == "v1beta/models") {
		return jsonResponse(r, http.StatusOK, map[string]any{"models": []any{}}), true
	}
	if r.Method != http.MethodPost {
		return geminiErrorResponse(r, http.StatusMethodNotAllowed, "method not allowed on Gemini model endpoint"), true
	}
	if !geminiModelPathRE.MatchString(path) {
		return geminiErrorResponse(r, http.StatusNotFound, "unsupported Gemini endpoint: "+r.URL.Path), true
	}
	return nil, false
}

func parseGeminiRequest(path string, query url.Values, body []byte) (Request, geminiMode, error) {
	m := geminiModelPathRE.FindStringSubmatch(strings.TrimPrefix(path, "/"))
	if m == nil {
		return Request{}, geminiModeJSON, fmt.Errorf("unsupported Gemini path %q", path)
	}
	modelName := m[1]
	action := m[2]
	mode := geminiModeJSON
	stream := false
	if action == "streamGenerateContent" {
		stream = true
		if query.Get("alt") == "sse" {
			mode = geminiModeSSE
		} else {
			mode = geminiModeArray
		}
	}

	raw, err := parseJSONObject(body)
	if err != nil {
		return Request{}, geminiModeJSON, err
	}

	var contents json.RawMessage
	if rawContents, ok := raw["contents"]; ok && len(rawContents) > 0 && string(rawContents) != "null" {
		contents = rawContents
	}

	configMap := make(map[string]json.RawMessage)
	if rawGenCfg, ok := raw["generationConfig"]; ok && len(rawGenCfg) > 0 && string(rawGenCfg) != "null" {
		if err := json.Unmarshal(rawGenCfg, &configMap); err != nil {
			return Request{}, geminiModeJSON, fmt.Errorf("parsing generationConfig: %w", err)
		}
	}
	for _, key := range geminiConfigFields {
		if v, ok := raw[key]; ok && len(v) > 0 && string(v) != "null" {
			configMap[key] = v
		}
	}

	var cfgRaw json.RawMessage
	if len(configMap) > 0 {
		cfgRaw, err = json.Marshal(configMap)
		if err != nil {
			return Request{}, geminiModeJSON, fmt.Errorf("encoding config: %w", err)
		}
	}

	return Request{
		Model:    modelName,
		Stream:   stream,
		Contents: contents,
		Config:   cfgRaw,
	}, mode, nil
}

func translateGeminiResponse(origReq *http.Request, hostResp *http.Response, mode geminiMode) *http.Response {
	if hostResp.StatusCode < 200 || hostResp.StatusCode >= 300 {
		body, err := readBounded(hostResp.Body, MaxBody)
		closeBody(hostResp.Body)
		if err != nil {
			return geminiErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint error: "+err.Error())
		}
		return forwardOrWrapGeminiError(origReq, hostResp.StatusCode, body)
	}

	if isEventStream(hostResp.Header.Get("Content-Type")) {
		return translateGeminiSSEHostResponse(origReq, hostResp, mode)
	}

	body, err := readBounded(hostResp.Body, MaxBody)
	closeBody(hostResp.Body)
	if err != nil {
		return geminiErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint response: "+err.Error())
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return geminiErrorResponse(origReq, http.StatusBadGateway, "model endpoint returned invalid JSON")
	}

	switch mode {
	case geminiModeSSE:
		payload, err := sseEvent(trimmed)
		if err != nil {
			return geminiErrorResponse(origReq, http.StatusBadGateway, "model endpoint returned invalid JSON")
		}
		return bytesResponse(origReq, http.StatusOK, "text/event-stream", payload)
	case geminiModeArray:
		payload := make([]byte, 0, len(trimmed)+2)
		payload = append(payload, '[')
		payload = append(payload, trimmed...)
		payload = append(payload, ']')
		return bytesResponse(origReq, http.StatusOK, "application/json", payload)
	default:
		return bytesResponse(origReq, http.StatusOK, "application/json", trimmed)
	}
}

func translateGeminiSSEHostResponse(origReq *http.Request, hostResp *http.Response, mode geminiMode) *http.Response {
	if mode == geminiModeJSON {
		defer closeBody(hostResp.Body)
		chunks, err := readAllCanonicalSSE(hostResp.Body)
		if err != nil {
			return geminiErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint stream: "+err.Error())
		}
		merged := mergeResponses(chunks)
		return jsonResponse(origReq, http.StatusOK, merged)
	}

	pr, pw := io.Pipe()
	go func() {
		defer closeBody(hostResp.Body)
		br := bufio.NewReader(hostResp.Body)
		wroteAny := false
		if mode == geminiModeArray {
			if _, err := pw.Write([]byte("[")); err != nil {
				closePipe(pw, err)
				return
			}
		}
		for {
			data, ok, err := readSSEEvent(br, MaxBody)
			if err != nil {
				closePipe(pw, err)
				return
			}
			if !ok {
				break
			}
			trimmed := strings.TrimSpace(data)
			if trimmed == "" || trimmed == "[DONE]" {
				continue
			}
			if !json.Valid([]byte(trimmed)) {
				closePipe(pw, fmt.Errorf("model endpoint sent invalid JSON in SSE event"))
				return
			}
			if mode == geminiModeSSE {
				chunk, err := sseEvent([]byte(trimmed))
				if err != nil {
					closePipe(pw, err)
					return
				}
				if _, err := pw.Write(chunk); err != nil {
					closePipe(pw, err)
					return
				}
			} else {
				if wroteAny {
					if _, err := pw.Write([]byte(",")); err != nil {
						closePipe(pw, err)
						return
					}
				}
				if _, err := pw.Write([]byte(trimmed)); err != nil {
					closePipe(pw, err)
					return
				}
				wroteAny = true
			}
		}
		if mode == geminiModeArray {
			if _, err := pw.Write([]byte("]")); err != nil {
				closePipe(pw, err)
				return
			}
		}
		closePipe(pw, nil)
	}()

	contentType := "application/json"
	if mode == geminiModeSSE {
		contentType = "text/event-stream"
	}
	return streamResponse(origReq, http.StatusOK, contentType, pr)
}

func forwardOrWrapGeminiError(r *http.Request, status int, body []byte) *http.Response {
	trimmed := bytes.TrimSpace(body)
	var probe struct {
		Error map[string]any `json:"error"`
	}
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &probe) == nil && probe.Error != nil {
		return bytesResponse(r, status, "application/json", trimmed)
	}
	msg := strings.TrimSpace(string(trimmed))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return geminiErrorResponse(r, status, msg)
}

func geminiErrorResponse(r *http.Request, status int, msg string) *http.Response {
	return jsonResponse(r, status, map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": msg,
			"status":  geminiErrorStatus(status),
		},
	})
}

func geminiErrorStatus(code int) string {
	switch code {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	default:
		return "INTERNAL"
	}
}

func isEventStream(contentType string) bool {
	if contentType == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mt, "text/event-stream")
}

// sseEvent frames the JSON data as one Gemini SSE event, on one line.
func sseEvent(data []byte) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("data: ")
	if err := json.Compact(&b, data); err != nil {
		return nil, err
	}
	b.WriteString("\r\n\r\n")
	return b.Bytes(), nil
}

// readAllCanonicalSSE reads the events of r, which together hold at most
// MaxBody bytes of data.
func readAllCanonicalSSE(r io.Reader) ([]*Response, error) {
	br := bufio.NewReader(r)
	var chunks []*Response
	left := MaxBody
	for {
		data, ok, err := readSSEEvent(br, left)
		if errors.Is(err, errSSEEventTooLarge) {
			return nil, errSSEResponseTooLarge
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			return chunks, nil
		}
		left -= len(data)
		trimmed := strings.TrimSpace(data)
		if trimmed == "" || trimmed == "[DONE]" {
			continue
		}
		var resp Response
		if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
			return nil, fmt.Errorf("decoding canonical SSE event: %w", err)
		}
		chunks = append(chunks, &resp)
	}
}

func closeBody(c io.Closer) {
	if c == nil {
		return
	}
	if err := c.Close(); err != nil {
		slog.Debug("closing model endpoint HTTP body", "error", err)
	}
}

func closePipe(pw *io.PipeWriter, err error) {
	if err != nil {
		if cerr := pw.CloseWithError(err); cerr != nil {
			slog.Debug("closing model stream pipe with error", "error", cerr)
		}
		return
	}
	if cerr := pw.Close(); cerr != nil {
		slog.Debug("closing model stream pipe", "error", cerr)
	}
}
