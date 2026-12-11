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

// Package modelendpoint translates coding agents' provider-specific HTTPS model
// requests (Gemini and Anthropic) into a single canonical genai-aligned JSON/SSE
// protocol sent to the host's --model-endpoint, and translates canonical
// responses back into each agent's native wire format.
package modelendpoint

import (
	"encoding/json"
	"strings"

	"github.com/a2aproject/a2a-serve/core/egress"
)

const (
	// HeaderContext carries the A2A context of the agent process.
	HeaderContext = egress.ProxyHeaderContext
	// HeaderTask carries the task of the turn in progress.
	HeaderTask = egress.ProxyHeaderTask
	// HeaderToken carries the run-scoped authentication token on requests
	// to a loopback HTTP model endpoint.
	HeaderToken = egress.ProxyHeaderToken
	// HeaderProvider names the intercepted provider ("gemini" or "anthropic").
	HeaderProvider = "A2A-Sidecar-Provider"

	// MaxBody bounds a model request body, non-streaming response body, or
	// single SSE event.
	MaxBody = 16 << 20
)

// Provider identifiers sent in HeaderProvider.
const (
	ProviderGemini    = "gemini"
	ProviderAnthropic = "anthropic"
)

// Content role values in canonical genai messages.
const (
	RoleUser  = "user"
	RoleModel = "model"
)

// Candidate finish reasons in canonical genai responses.
const (
	FinishReasonStop      = "STOP"
	FinishReasonMaxTokens = "MAX_TOKENS"
)

// Request is the canonical JSON request posted to --model-endpoint. Its fields
// mirror ADK's model.LLMRequest / google.golang.org/genai JSON schemas.
type Request struct {
	Model    string          `json:"model"`
	Stream   bool            `json:"stream,omitempty"`
	Contents json.RawMessage `json:"contents,omitempty"`
	Config   json.RawMessage `json:"config,omitempty"`
}

// Response is the canonical JSON response (or SSE event payload) returned by
// --model-endpoint, matching google.golang.org/genai.GenerateContentResponse.
type Response struct {
	Candidates    []*Candidate   `json:"candidates,omitempty"`
	UsageMetadata *UsageMetadata `json:"usageMetadata,omitempty"`
	ModelVersion  string         `json:"modelVersion,omitempty"`
}

// Candidate matches genai.Candidate.
type Candidate struct {
	Content      *Content `json:"content,omitempty"`
	FinishReason string   `json:"finishReason,omitempty"`
	Index        int32    `json:"index,omitempty"`
}

// Content matches genai.Content.
type Content struct {
	Role  string  `json:"role,omitempty"`
	Parts []*Part `json:"parts,omitempty"`
}

// Part matches genai.Part.
type Part struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature []byte            `json:"thoughtSignature,omitempty"`
	InlineData       *Blob             `json:"inlineData,omitempty"`
	FunctionCall     *FunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *FunctionResponse `json:"functionResponse,omitempty"`
}

// Blob matches genai.Blob.
type Blob struct {
	MIMEType string `json:"mimeType,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

// FunctionCall matches genai.FunctionCall.
type FunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

// FunctionResponse matches genai.FunctionResponse.
type FunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name,omitempty"`
	Response map[string]any `json:"response,omitempty"`
}

// UsageMetadata matches genai.GenerateContentResponseUsageMetadata.
type UsageMetadata struct {
	PromptTokenCount     int32 `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount int32 `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount      int32 `json:"totalTokenCount,omitempty"`
}

// GenerateConfig matches the subset of genai.GenerateContentConfig populated by
// non-Gemini provider translators.
type GenerateConfig struct {
	SystemInstruction *Content        `json:"systemInstruction,omitempty"`
	Temperature       *float32        `json:"temperature,omitempty"`
	TopP              *float32        `json:"topP,omitempty"`
	TopK              *float32        `json:"topK,omitempty"`
	MaxOutputTokens   int32           `json:"maxOutputTokens,omitempty"`
	StopSequences     []string        `json:"stopSequences,omitempty"`
	Tools             []*Tool         `json:"tools,omitempty"`
	ToolConfig        *ToolConfig     `json:"toolConfig,omitempty"`
	ThinkingConfig    *ThinkingConfig `json:"thinkingConfig,omitempty"`
}

// Tool matches genai.Tool.
type Tool struct {
	FunctionDeclarations []*FunctionDeclaration `json:"functionDeclarations,omitempty"`
}

// FunctionDeclaration matches genai.FunctionDeclaration.
type FunctionDeclaration struct {
	Name                 string          `json:"name,omitempty"`
	Description          string          `json:"description,omitempty"`
	ParametersJsonSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

// ToolConfig matches genai.ToolConfig.
type ToolConfig struct {
	FunctionCallingConfig *FunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

// FunctionCallingConfig matches genai.FunctionCallingConfig.
type FunctionCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// ThinkingConfig matches genai.ThinkingConfig.
type ThinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts,omitempty"`
	ThinkingBudget  *int32 `json:"thinkingBudget,omitempty"`
}

func mergeResponses(chunks []*Response) *Response {
	var parts []*Part
	var finishReason string
	var usage *UsageMetadata
	var modelVersion string
	for _, chunk := range chunks {
		if chunk == nil {
			continue
		}
		if chunk.ModelVersion != "" {
			modelVersion = chunk.ModelVersion
		}
		if chunk.UsageMetadata != nil {
			usage = chunk.UsageMetadata
		}
		for _, cand := range chunk.Candidates {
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
	return &Response{
		Candidates: []*Candidate{
			{
				Content: &Content{
					Role:  RoleModel,
					Parts: mergeTextParts(parts),
				},
				FinishReason: finishReason,
				Index:        0,
			},
		},
		UsageMetadata: usage,
		ModelVersion:  modelVersion,
	}
}

func mergeTextParts(parts []*Part) []*Part {
	out := make([]*Part, 0, len(parts))
	// text holds the text of the last part of out while more parts merge
	// into it.
	var text strings.Builder
	merging := false
	flush := func() {
		if merging {
			last := *out[len(out)-1]
			last.Text = text.String()
			out[len(out)-1] = &last
		}
		text.Reset()
		merging = false
	}
	for _, p := range parts {
		if p == nil {
			continue
		}
		if len(out) > 0 && mergeable(out[len(out)-1], p) {
			if !merging {
				text.WriteString(out[len(out)-1].Text)
				merging = true
			}
			text.WriteString(p.Text)
			continue
		}
		flush()
		out = append(out, p)
	}
	flush()
	return out
}

// mergeable reports whether the text of p can join that of prev.
func mergeable(prev, p *Part) bool {
	return isPlainTextPart(p) && isPlainTextPart(prev) && p.Thought == prev.Thought && len(p.ThoughtSignature) == 0 && len(prev.ThoughtSignature) == 0
}

func isPlainTextPart(p *Part) bool {
	return p.FunctionCall == nil && p.FunctionResponse == nil && p.InlineData == nil
}
