# a2a-serve-sidecar model endpoint

This page specifies the canonical model endpoint that a host gives `a2a-serve-sidecar` with `--model-endpoint`, for authors of hosts in any language.

> [!NOTE]
> `a2a-serve-sidecar` is new and planned for the next release. This protocol may still change.

## Overview

When `--model-endpoint` is set, `a2a-serve-sidecar` intercepts HTTPS requests to the Gemini (`generativelanguage.googleapis.com`) and Anthropic (`api.anthropic.com`) APIs, gives the agent placeholder API keys unless `--env` or `--secret` sets them, and translates each inference call into one canonical `genai`-aligned JSON request.

`--model-endpoint` takes an `http://host:port[/path]` or `unix:///path` URL and needs `--sandbox docker`, `gvisor` or `bwrap`. Over loopback `http://`, `a2a-serve-sidecar` sends the host's run-scoped token in `A2A-Sidecar-Token`; see [Loopback authentication](a2a-serve-sidecar.md#loopback-authentication).

> [!NOTE]
> TODO: Support for additional model providers (such as OpenAI, OpenRouter and Vertex) and `--sandbox local` is planned.

## Request

For every Gemini (`:generateContent`, `:streamGenerateContent`) or Anthropic (`/v1/messages`) inference call, `a2a-serve-sidecar` sends `POST` to `--model-endpoint` with `Content-Type: application/json`.

Headers sent by `a2a-serve-sidecar`:

| Header | Value |
| --- | --- |
| `A2A-Sidecar-Provider` | `gemini` or `anthropic` |
| `A2A-Sidecar-Context` | The A2A context of the agent process |
| `A2A-Sidecar-Task` | The task of the turn in progress, when known |
| `A2A-Sidecar-Token` | The host's run-scoped token, on loopback `http://` endpoints |
| `Accept` | `text/event-stream, application/json` when `stream` is `true`, and `application/json` otherwise |

`a2a-serve-sidecar` builds a fresh HTTP request, so sandbox headers and placeholder API keys never reach the host.

Request body:

```json
{
  "model": "claude-sonnet-4-5",
  "stream": true,
  "contents": [
    {"role": "user", "parts": [{"text": "List the files of the workspace"}]}
  ],
  "config": {
    "systemInstruction": {"parts": [{"text": "You are a coding assistant."}]},
    "temperature": 0.2,
    "maxOutputTokens": 4096,
    "tools": [
      {"functionDeclarations": [{"name": "echo", "description": "Echo text", "parametersJsonSchema": {"type": "object"}}]}
    ]
  }
}
```

`contents` and `config` match the JSON representations of `genai.Content` and `genai.GenerateContentConfig`. For Gemini requests, `a2a-serve-sidecar` flattens `generationConfig` together with top-level `systemInstruction`, `tools`, `toolConfig`, `safetySettings`, `cachedContent` and `labels` into `config`. For Anthropic requests, `a2a-serve-sidecar` translates `system`, `messages` (text, thinking, `tool_use`, `tool_result` and base64 `image` blocks), `tools`, `tool_choice`, `thinking` and sampling parameters into `contents` and `config`.

## Response

The host answers with `genai.GenerateContentResponse` JSON:

- **Non-streaming (`Content-Type: application/json`):** one JSON object with `candidates`, optional `usageMetadata` and optional `modelVersion`. When the agent asked for a stream and the host returns a single JSON answer, `a2a-serve-sidecar` frames it as a complete provider stream.
- **Streaming (`Content-Type: text/event-stream`):** Server-Sent Events whose `data:` payload is a `genai.GenerateContentResponse` JSON chunk. `a2a-serve-sidecar` translates and flushes each chunk to the agent as it arrives.

```
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Here are the files."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}

```

Non-2xx responses from the host are returned to the agent with the same HTTP status code, wrapped in the calling provider's error JSON format.

## Limits

[Limits](limits.md#a2a-serve-sidecar) lists the body size, event size and timeout limits for `--model-endpoint`.
