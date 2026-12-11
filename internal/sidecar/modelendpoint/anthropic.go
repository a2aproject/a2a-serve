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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicBlock struct {
	Type      string               `json:"type"`
	Text      string               `json:"text,omitempty"`
	Thinking  string               `json:"thinking,omitempty"`
	Signature string               `json:"signature,omitempty"`
	ID        string               `json:"id,omitempty"`
	Name      string               `json:"name,omitempty"`
	Input     map[string]any       `json:"input,omitempty"`
	ToolUseID string               `json:"tool_use_id,omitempty"`
	Content   any                  `json:"content,omitempty"`
	Source    *anthropicMediaBlock `json:"source,omitempty"`
}

type anthropicMediaBlock struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int32  `json:"budget_tokens,omitempty"`
}

func handleAnthropicLocal(r *http.Request) (*http.Response, bool) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		return jsonResponse(r, http.StatusOK, map[string]any{"data": []any{}, "has_more": false}), true
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/count_tokens":
		return anthropicErrorResponse(r, http.StatusNotImplemented, "count_tokens is not supported by --model-endpoint"), true
	case r.Method != http.MethodPost:
		return anthropicErrorResponse(r, http.StatusMethodNotAllowed, "method not allowed on Anthropic model endpoint"), true
	case r.URL.Path != "/v1/messages":
		return anthropicErrorResponse(r, http.StatusNotFound, "unsupported Anthropic endpoint: "+r.URL.Path), true
	default:
		return nil, false
	}
}

func parseAnthropicRequest(body []byte) (Request, error) {
	raw, err := parseJSONObject(body)
	if err != nil {
		return Request{}, err
	}

	var modelName string
	if v, ok := raw["model"]; ok {
		if err := json.Unmarshal(v, &modelName); err != nil {
			return Request{}, fmt.Errorf("parsing model: %w", err)
		}
	}
	var stream bool
	if v, ok := raw["stream"]; ok {
		if err := json.Unmarshal(v, &stream); err != nil {
			return Request{}, fmt.Errorf("parsing stream: %w", err)
		}
	}

	cfg := &GenerateConfig{}
	hasCfg := false
	if v, ok := raw["system"]; ok && len(v) > 0 && string(v) != "null" {
		parts, err := parseAnthropicContent(v, nil)
		if err != nil {
			return Request{}, fmt.Errorf("parsing system: %w", err)
		}
		cfg.SystemInstruction = &Content{Parts: parts}
		hasCfg = true
	}
	if v, ok := raw["max_tokens"]; ok && string(v) != "null" {
		var maxTok int32
		if err := json.Unmarshal(v, &maxTok); err != nil {
			return Request{}, fmt.Errorf("parsing max_tokens: %w", err)
		}
		cfg.MaxOutputTokens = maxTok
		hasCfg = true
	}
	if v, ok := raw["temperature"]; ok && string(v) != "null" {
		var temp float32
		if err := json.Unmarshal(v, &temp); err != nil {
			return Request{}, fmt.Errorf("parsing temperature: %w", err)
		}
		cfg.Temperature = &temp
		hasCfg = true
	}
	if v, ok := raw["top_p"]; ok && string(v) != "null" {
		var topP float32
		if err := json.Unmarshal(v, &topP); err != nil {
			return Request{}, fmt.Errorf("parsing top_p: %w", err)
		}
		cfg.TopP = &topP
		hasCfg = true
	}
	if v, ok := raw["top_k"]; ok && string(v) != "null" {
		var topK float32
		if err := json.Unmarshal(v, &topK); err != nil {
			return Request{}, fmt.Errorf("parsing top_k: %w", err)
		}
		cfg.TopK = &topK
		hasCfg = true
	}
	if v, ok := raw["stop_sequences"]; ok && string(v) != "null" {
		var stops []string
		if err := json.Unmarshal(v, &stops); err != nil {
			return Request{}, fmt.Errorf("parsing stop_sequences: %w", err)
		}
		cfg.StopSequences = stops
		hasCfg = true
	}
	if v, ok := raw["thinking"]; ok && len(v) > 0 && string(v) != "null" {
		var th anthropicThinking
		if err := json.Unmarshal(v, &th); err != nil {
			return Request{}, fmt.Errorf("parsing thinking: %w", err)
		}
		if th.Type == "enabled" || th.Type == "adaptive" {
			tc := &ThinkingConfig{IncludeThoughts: true}
			if th.BudgetTokens > 0 {
				budget := th.BudgetTokens
				tc.ThinkingBudget = &budget
			}
			cfg.ThinkingConfig = tc
			hasCfg = true
		}
	}
	if v, ok := raw["tools"]; ok && len(v) > 0 && string(v) != "null" {
		var tools []anthropicTool
		if err := json.Unmarshal(v, &tools); err != nil {
			return Request{}, fmt.Errorf("parsing tools: %w", err)
		}
		var decls []*FunctionDeclaration
		for _, t := range tools {
			if t.Name == "" {
				continue
			}
			decls = append(decls, &FunctionDeclaration{
				Name:                 t.Name,
				Description:          t.Description,
				ParametersJsonSchema: t.InputSchema,
			})
		}
		if len(decls) > 0 {
			cfg.Tools = []*Tool{{FunctionDeclarations: decls}}
			hasCfg = true
		}
	}
	if v, ok := raw["tool_choice"]; ok && len(v) > 0 && string(v) != "null" {
		var tc anthropicToolChoice
		if err := json.Unmarshal(v, &tc); err != nil {
			return Request{}, fmt.Errorf("parsing tool_choice: %w", err)
		}
		if fcc := mapAnthropicToolChoice(tc); fcc != nil {
			cfg.ToolConfig = &ToolConfig{FunctionCallingConfig: fcc}
			hasCfg = true
		}
	}

	var contents []*Content
	toolNamesByID := map[string]string{}
	if rawMsgs, ok := raw["messages"]; ok && len(rawMsgs) > 0 && string(rawMsgs) != "null" {
		var msgs []anthropicMessage
		if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
			return Request{}, fmt.Errorf("parsing messages: %w", err)
		}
		for _, m := range msgs {
			parts, err := parseAnthropicContent(m.Content, toolNamesByID)
			if err != nil {
				return Request{}, fmt.Errorf("parsing message content: %w", err)
			}
			role := RoleUser
			if m.Role == "assistant" {
				role = RoleModel
			}
			contents = append(contents, &Content{Role: role, Parts: parts})
		}
	}

	var contentsRaw json.RawMessage
	if len(contents) > 0 {
		contentsRaw, err = json.Marshal(contents)
		if err != nil {
			return Request{}, fmt.Errorf("encoding contents: %w", err)
		}
	}
	var cfgRaw json.RawMessage
	if hasCfg {
		cfgRaw, err = json.Marshal(cfg)
		if err != nil {
			return Request{}, fmt.Errorf("encoding config: %w", err)
		}
	}

	return Request{
		Model:    modelName,
		Stream:   stream,
		Contents: contentsRaw,
		Config:   cfgRaw,
	}, nil
}

func mapAnthropicToolChoice(tc anthropicToolChoice) *FunctionCallingConfig {
	switch tc.Type {
	case "auto":
		return &FunctionCallingConfig{Mode: "AUTO"}
	case "any":
		return &FunctionCallingConfig{Mode: "ANY"}
	case "none":
		return &FunctionCallingConfig{Mode: "NONE"}
	case "tool":
		if tc.Name == "" {
			return &FunctionCallingConfig{Mode: "ANY"}
		}
		return &FunctionCallingConfig{Mode: "ANY", AllowedFunctionNames: []string{tc.Name}}
	default:
		return nil
	}
}

func parseAnthropicContent(raw json.RawMessage, toolNamesByID map[string]string) ([]*Part, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		return []*Part{{Text: text}}, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, err
	}
	parts := make([]*Part, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, &Part{Text: b.Text})
		case "thinking":
			p := &Part{Text: b.Thinking, Thought: true}
			if b.Signature != "" {
				p.ThoughtSignature = []byte(b.Signature)
			}
			parts = append(parts, p)
		case "tool_use":
			if toolNamesByID != nil && b.ID != "" && b.Name != "" {
				toolNamesByID[b.ID] = b.Name
			}
			parts = append(parts, &Part{
				FunctionCall: &FunctionCall{ID: b.ID, Name: b.Name, Args: b.Input},
			})
		case "tool_result":
			name := b.ToolUseID
			if toolNamesByID != nil {
				if resolved := toolNamesByID[b.ToolUseID]; resolved != "" {
					name = resolved
				}
			}
			parts = append(parts, &Part{
				FunctionResponse: &FunctionResponse{
					ID:       b.ToolUseID,
					Name:     name,
					Response: map[string]any{"content": b.Content},
				},
			})
		case "image":
			if b.Source != nil && b.Source.Type == "base64" && b.Source.Data != "" {
				decoded, err := base64.StdEncoding.DecodeString(b.Source.Data)
				if err != nil {
					return nil, fmt.Errorf("decoding base64 image block: %w", err)
				}
				parts = append(parts, &Part{
					InlineData: &Blob{MIMEType: b.Source.MediaType, Data: decoded},
				})
			}
		}
	}
	return parts, nil
}

func translateAnthropicResponse(origReq *http.Request, hostResp *http.Response, reqModel string, wantStream bool) *http.Response {
	if hostResp.StatusCode < 200 || hostResp.StatusCode >= 300 {
		body, err := readBounded(hostResp.Body, MaxBody)
		closeBody(hostResp.Body)
		if err != nil {
			return anthropicErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint error: "+err.Error())
		}
		return forwardOrWrapAnthropicError(origReq, hostResp.StatusCode, body)
	}

	if isEventStream(hostResp.Header.Get("Content-Type")) {
		if !wantStream {
			defer closeBody(hostResp.Body)
			chunks, err := readAllCanonicalSSE(hostResp.Body)
			if err != nil {
				return anthropicErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint stream: "+err.Error())
			}
			return renderAnthropicJSONResponse(origReq, mergeResponses(chunks), reqModel)
		}
		return streamAnthropicSSE(origReq, hostResp, reqModel)
	}

	body, err := readBounded(hostResp.Body, MaxBody)
	closeBody(hostResp.Body)
	if err != nil {
		return anthropicErrorResponse(origReq, http.StatusBadGateway, "reading model endpoint response: "+err.Error())
	}
	var resp Response
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &resp); err != nil {
			return anthropicErrorResponse(origReq, http.StatusBadGateway, "decoding model endpoint response: "+err.Error())
		}
	}
	if !wantStream {
		return renderAnthropicJSONResponse(origReq, &resp, reqModel)
	}
	enc := &anthropicSSEEncoder{defaultModel: reqModel}
	var buf bytes.Buffer
	chunk, err := enc.encode(&resp)
	if err != nil {
		return anthropicErrorResponse(origReq, http.StatusBadGateway, "encoding Anthropic SSE response: "+err.Error())
	}
	buf.Write(chunk)
	tail, err := enc.finish()
	if err != nil {
		return anthropicErrorResponse(origReq, http.StatusBadGateway, "finishing Anthropic SSE response: "+err.Error())
	}
	buf.Write(tail)
	return bytesResponse(origReq, http.StatusOK, "text/event-stream", buf.Bytes())
}

func renderAnthropicJSONResponse(r *http.Request, resp *Response, reqModel string) *http.Response {
	var parts []*Part
	var finishReason string
	if resp != nil {
		for _, cand := range resp.Candidates {
			if cand == nil {
				continue
			}
			if cand.Content != nil {
				parts = append(parts, cand.Content.Parts...)
			}
			if cand.FinishReason != "" {
				finishReason = cand.FinishReason
			}
		}
	}
	blocks, hasToolUse := encodeAnthropicResponseBlocks(parts)
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": ""}}
	}
	modelName := reqModel
	if resp != nil && resp.ModelVersion != "" {
		modelName = resp.ModelVersion
	}
	if modelName == "" {
		modelName = "claude"
	}
	usage := map[string]any{"input_tokens": int32(0), "output_tokens": int32(0)}
	if resp != nil && resp.UsageMetadata != nil {
		usage["input_tokens"] = resp.UsageMetadata.PromptTokenCount
		usage["output_tokens"] = resp.UsageMetadata.CandidatesTokenCount
	}
	stopReason := anthropicStopReason(finishReason, hasToolUse)
	return jsonResponse(r, http.StatusOK, map[string]any{
		"id":            "msg_sidecar",
		"type":          "message",
		"role":          "assistant",
		"model":         modelName,
		"content":       blocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         usage,
	})
}

func streamAnthropicSSE(origReq *http.Request, hostResp *http.Response, reqModel string) *http.Response {
	pr, pw := io.Pipe()
	go func() {
		defer closeBody(hostResp.Body)
		br := bufio.NewReader(hostResp.Body)
		enc := &anthropicSSEEncoder{defaultModel: reqModel}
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
			var chunk Response
			if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
				closePipe(pw, fmt.Errorf("decoding canonical SSE event: %w", err))
				return
			}
			out, err := enc.encode(&chunk)
			if err != nil {
				closePipe(pw, err)
				return
			}
			if len(out) > 0 {
				if _, err := pw.Write(out); err != nil {
					closePipe(pw, err)
					return
				}
			}
		}
		tail, err := enc.finish()
		if err != nil {
			closePipe(pw, err)
			return
		}
		if len(tail) > 0 {
			if _, err := pw.Write(tail); err != nil {
				closePipe(pw, err)
				return
			}
		}
		closePipe(pw, nil)
	}()
	return streamResponse(origReq, http.StatusOK, "text/event-stream", pr)
}

func encodeAnthropicResponseBlocks(parts []*Part) ([]map[string]any, bool) {
	blocks := make([]map[string]any, 0, len(parts))
	hasToolUse := false
	toolSeq := 0
	for _, p := range parts {
		if p == nil {
			continue
		}
		switch {
		case p.FunctionCall != nil:
			hasToolUse = true
			toolSeq++
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("toolu_sidecar_%d", toolSeq)
			}
			input := p.FunctionCall.Args
			if input == nil {
				input = map[string]any{}
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  p.FunctionCall.Name,
				"input": input,
			})
		case p.Thought:
			blk := map[string]any{
				"type":     "thinking",
				"thinking": p.Text,
			}
			if len(p.ThoughtSignature) > 0 {
				blk["signature"] = string(p.ThoughtSignature)
			}
			blocks = append(blocks, blk)
		case p.Text != "":
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": p.Text,
			})
		}
	}
	return blocks, hasToolUse
}

type anthropicSSEEncoder struct {
	defaultModel string
	started      bool
	openType     string
	blockIndex   int
	toolSeq      int
	hasToolUse   bool
	modelVersion string
	finishReason string
	usage        *UsageMetadata
}

func (e *anthropicSSEEncoder) encode(resp *Response) ([]byte, error) {
	if resp == nil {
		return nil, nil
	}
	if resp.ModelVersion != "" {
		e.modelVersion = resp.ModelVersion
	}
	if resp.UsageMetadata != nil {
		e.usage = resp.UsageMetadata
	}

	var parts []*Part
	for _, cand := range resp.Candidates {
		if cand == nil {
			continue
		}
		if cand.Content != nil {
			parts = append(parts, cand.Content.Parts...)
		}
		if cand.FinishReason != "" {
			e.finishReason = cand.FinishReason
		}
	}

	var buf bytes.Buffer
	if !e.started {
		if err := e.writeMessageStart(&buf); err != nil {
			return nil, err
		}
	}
	for _, p := range parts {
		if p == nil {
			continue
		}
		if p.FunctionCall != nil {
			if err := e.closeOpenBlock(&buf); err != nil {
				return nil, err
			}
			e.hasToolUse = true
			e.toolSeq++
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("toolu_sidecar_%d", e.toolSeq)
			}
			startEv, err := formatAnthropicSSEEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": e.blockIndex,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  p.FunctionCall.Name,
					"input": map[string]any{},
				},
			})
			if err != nil {
				return nil, err
			}
			buf.Write(startEv)

			args := p.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			argsJSON, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			deltaEv, err := formatAnthropicSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": e.blockIndex,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)},
			})
			if err != nil {
				return nil, err
			}
			buf.Write(deltaEv)

			stopEv, err := formatAnthropicSSEEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": e.blockIndex,
			})
			if err != nil {
				return nil, err
			}
			buf.Write(stopEv)
			e.blockIndex++
			continue
		}

		if p.Text == "" && (!p.Thought || len(p.ThoughtSignature) == 0) {
			continue
		}
		blockType := "text"
		deltaType := "text_delta"
		deltaField := "text"
		startBlock := map[string]any{"type": "text", "text": ""}
		if p.Thought {
			blockType = "thinking"
			deltaType = "thinking_delta"
			deltaField = "thinking"
			startBlock = map[string]any{"type": "thinking", "thinking": ""}
		}
		if e.openType != "" && e.openType != blockType {
			if err := e.closeOpenBlock(&buf); err != nil {
				return nil, err
			}
		}
		if e.openType == "" {
			ev, err := formatAnthropicSSEEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         e.blockIndex,
				"content_block": startBlock,
			})
			if err != nil {
				return nil, err
			}
			buf.Write(ev)
			e.openType = blockType
		}
		if p.Text != "" {
			ev, err := formatAnthropicSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": e.blockIndex,
				"delta": map[string]any{"type": deltaType, deltaField: p.Text},
			})
			if err != nil {
				return nil, err
			}
			buf.Write(ev)
		}
		if p.Thought && len(p.ThoughtSignature) > 0 {
			ev, err := formatAnthropicSSEEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": e.blockIndex,
				"delta": map[string]any{"type": "signature_delta", "signature": string(p.ThoughtSignature)},
			})
			if err != nil {
				return nil, err
			}
			buf.Write(ev)
		}
	}
	return buf.Bytes(), nil
}

func (e *anthropicSSEEncoder) finish() ([]byte, error) {
	var buf bytes.Buffer
	if !e.started {
		if err := e.writeMessageStart(&buf); err != nil {
			return nil, err
		}
	}
	if err := e.closeOpenBlock(&buf); err != nil {
		return nil, err
	}
	usage := map[string]any{"input_tokens": int32(0), "output_tokens": int32(0)}
	if e.usage != nil {
		usage["input_tokens"] = e.usage.PromptTokenCount
		usage["output_tokens"] = e.usage.CandidatesTokenCount
	}
	deltaEv, err := formatAnthropicSSEEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStopReason(e.finishReason, e.hasToolUse), "stop_sequence": nil},
		"usage": usage,
	})
	if err != nil {
		return nil, err
	}
	buf.Write(deltaEv)
	stopEv, err := formatAnthropicSSEEvent("message_stop", map[string]any{"type": "message_stop"})
	if err != nil {
		return nil, err
	}
	buf.Write(stopEv)
	return buf.Bytes(), nil
}

func (e *anthropicSSEEncoder) writeMessageStart(buf *bytes.Buffer) error {
	modelName := e.modelVersion
	if modelName == "" {
		modelName = e.defaultModel
	}
	if modelName == "" {
		modelName = "claude"
	}
	usage := map[string]any{"input_tokens": int32(0), "output_tokens": int32(0)}
	if e.usage != nil {
		usage["input_tokens"] = e.usage.PromptTokenCount
		usage["output_tokens"] = e.usage.CandidatesTokenCount
	}
	ev, err := formatAnthropicSSEEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            "msg_sidecar",
			"type":          "message",
			"role":          "assistant",
			"model":         modelName,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         usage,
		},
	})
	if err != nil {
		return err
	}
	buf.Write(ev)
	e.started = true
	return nil
}

func (e *anthropicSSEEncoder) closeOpenBlock(buf *bytes.Buffer) error {
	if e.openType == "" {
		return nil
	}
	ev, err := formatAnthropicSSEEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": e.blockIndex,
	})
	if err != nil {
		return err
	}
	buf.Write(ev)
	e.openType = ""
	e.blockIndex++
	return nil
}

func anthropicStopReason(finishReason string, hasToolUse bool) string {
	if hasToolUse {
		return "tool_use"
	}
	if finishReason == FinishReasonMaxTokens {
		return "max_tokens"
	}
	return "end_turn"
}

func formatAnthropicSSEEvent(event string, data any) ([]byte, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, b), nil
}

func forwardOrWrapAnthropicError(r *http.Request, status int, body []byte) *http.Response {
	trimmed := bytes.TrimSpace(body)
	var probe struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &probe) == nil && probe.Type == "error" && probe.Error != nil {
		return bytesResponse(r, status, "application/json", trimmed)
	}
	msg := strings.TrimSpace(string(trimmed))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return anthropicErrorResponse(r, status, msg)
}

func anthropicErrorResponse(r *http.Request, status int, msg string) *http.Response {
	return jsonResponse(r, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    anthropicErrorType(status),
			"message": msg,
		},
	})
}

func anthropicErrorType(code int) string {
	switch code {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		return "api_error"
	}
}
