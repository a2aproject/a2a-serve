# Go ADK Host with `a2a-serve-sidecar`

This example runs opencode inside a sandbox from a Go ADK host using `a2a-serve-sidecar`, so ADK owns the model calls, host tools, guardrail plugins, and per-session workspaces.

## How it works

```text
ADK Runner / Web UI (cmd/demo)
  │  runner.PluginConfig (GuardrailPlugin)
  ▼
SandboxAgent (remoteagent/v2)
  │  A2A (Authorization: Bearer, ContextID = ADK session ID)
  ▼
a2a-serve-sidecar ── ACP ──► Container (opencode or claude, placeholder keys only)
  │
  │  Egress boundary + loopback HTTP (A2A-Sidecar-Token, A2A-Sidecar-Context)
  ▼
A2AServeBackend
  ├── /a/<name>/model ─► BeforeModelCallback ─► ADK model.LLM ─► AfterModelCallback
  ├── /a/<name>/mcp   ─► hooks/beforeTool & hooks/afterTool + ADK host tools
  └── /workspace/...  ─► SessionWorkspace (fsys.Memory ─► ADK ArtifactService)
```

During a turn, `SandboxAgent` registers the active ADK `InvocationContext` under `(agentName, sessionID)` and sends the user message to `a2a-serve-sidecar` over A2A. `a2a-serve-sidecar` runs the coding agent in a sandboxed container with no real API keys and routes every model call, MCP tool call, permission hook, and workspace file operation back to `A2AServeBackend` tagged with `A2A-Sidecar-Context`. `A2AServeBackend` looks up the active `InvocationContext` for that agent and session ID and invokes your ADK `model.LLM`, `tool.Tool` implementations, and runner plugins (`plugin.FromContext`) on the host.

## Components

- **`A2AServeBackend` (`backend.go`):** starts and reuses `a2a-serve-sidecar` subprocesses and serves the shared loopback control endpoints (`/a/<name>/mcp`, `/a/<name>/model`, `/workspace/...`), routing each request to the active ADK `InvocationContext` for that agent and session.
- **`SandboxAgent` (`sandbox_agent.go`):** configures the agent profile (`opencode` or `claude`) and ADK `model.LLM`, delegates A2A calls to `remoteagent/v2` (`remoteagent.NewA2A` with session ID as `ContextID`, Bearer token auth, and `input-required` task resumption), and syncs workspace files to ADK artifacts when a turn finishes.
- **`SessionWorkspace` (`workspace.go`):** wraps `github.com/a2aproject/a2a-serve/core/fsys` (`fsys.Memory` and `fsys.Handler`) to serve one seeded workspace tree per ADK session and save workspace files to ADK's `ArtifactService`.
- **`GuardrailPlugin` (`guardrail.go`):** a standard ADK `plugin.Plugin` registered once on the ADK runner (`runner.PluginConfig`) and read via `plugin.FromContext`. It enforces model and tool guardrails: blocking prompts that contain `BLOCK_MODEL_CALL` and denying shell commands that match `rm -rf*` or `rm -fr*`.
- **Host ADK tools (`tools.go`):** three demo ADK tools served over MCP at `/a/<name>/mcp` using `github.com/modelcontextprotocol/go-sdk/mcp` (`mcp.AddTool` and `mcp.AddReceivingCustomMethod`):
  - `echo`: echoes text back from the host process.
  - `get_deployment_policy`: looks up deployment policy for `payments` or `search`.
  - `deploy_service`: configured with `RequireConfirmation: true`, records the deployment, and returns a `deployment_id`, `deployed_at` timestamp, and summary `message`.

## Model calls and callbacks

`a2a-serve-sidecar` starts with `--model-endpoint`, which sends every Gemini and Anthropic inference call from the sandbox to `/a/<name>/model` in canonical `genai` JSON/SSE format (`{"model", "stream", "contents", "config"}` and `genai.GenerateContentResponse`):

- `BeforeModelCallback` receives the decoded `model.LLMRequest` (`Model`, `Contents`, `Config`). Edits pass through to ADK's `model.LLM.GenerateContent`. A callback that returns a `*model.LLMResponse` answers the agent directly and skips the model call.
- `AfterModelCallback` receives each streamed `model.LLMResponse` chunk as it arrives (or the full response for non-streaming calls), and a returned `*model.LLMResponse` replaces it.
- Runner plugin callbacks run first, followed by callbacks configured on `SandboxAgent`. The first callback that returns a response wins.
- Every model call runs through the ADK `model.LLM` on the host, so API keys and Vertex ADC credentials stay outside the sandbox.

## Tool calls, callbacks, and confirmations

Tool calls follow two paths depending on where the tool runs:

- **Host ADK tools (`host.*`):** Exposed to the agent as MCP server `host`. When the agent asks to call a `host.*` tool, `a2a-serve-sidecar` invokes `hooks/beforeTool`. `A2AServeBackend` checks `ConfirmableTool.RequiresConfirmation()` (provided by `NewFunctionTool`, which wraps `functiontool.New`):
  - Tools without confirmation (`echo`, `get_deployment_policy`) return `allow`.
  - Tools with `RequireConfirmation: true` (`deploy_service`) return `ask`. `a2a-serve-sidecar` pauses the A2A task in `input-required` and prompts the user to reply `once`, `always`, or `reject`. `SandboxAgent` tracks the paused `TaskID` for that session and attaches it to the user's reply so the same task resumes.
  - Once approved, the sandbox's MCP `tools/call` reaches `callADKTool`, which runs ADK `BeforeToolCallback`s, executes the ADK tool with the real MCP arguments, and runs `AfterToolCallback`s on the result.
- **Sandbox tools (`bash`, `edit`, `write`, etc.):** When the agent asks permission, `a2a-serve-sidecar` invokes `hooks/beforeTool` with `call.input` and `call.command`. `A2AServeBackend` maps those into `toolArgs` and runs ADK `BeforeToolCallback`s directly. If a callback returns an error or override map (as `GuardrailPlugin` does for `rm -rf*` and `rm -fr*`), `hooks/beforeTool` returns `deny`. When any tool finishes, `hooks/afterTool` triggers ADK `AfterToolCallback`s. Read-only tools that opencode runs without asking (`read`, `search`, `list`) fire `hooks/afterTool` only.

## Workspaces, sessions, and authentication

- **Per-session workspaces:** `SessionWorkspace` seeds a separate `fsys.Memory` tree from `workspace/` (`sample.py`) on first use for each ADK session, so parallel sessions stay isolated. It retains the 256 most recently used sessions (`maxSessions`); call `SessionWorkspace.Forget(sessionID)` to drop a finished session. At the end of each turn, `SandboxAgent` copies workspace files into ADK's `ArtifactService` under `workspace:<path>`.
- **Session routing:** `A2AServeBackend` routes every control request by the agent name in the path (`/a/<name>/mcp`, `/a/<name>/model`) and the `A2A-Sidecar-Context` header (set to the ADK session ID), so multiple `SandboxAgent`s can run concurrently in the same ADK session without colliding. Requests with no running invocation for that agent and context fail: tool calls return `isError`, and model calls return `403`.
- **Tool call approval headers:** In sandboxed modes (`docker`, `gvisor`, `bwrap`), `callADKTool` requires an `A2A-Sidecar-Call` header matching a host tool call recorded by `hooks/beforeTool` for that agent, context, and tool. Single-use approvals (`A2A-Sidecar-Approval: once`) are consumed immediately; session approvals (`always`) keep the first approved call ID for subsequent calls to that tool in the same session, and unexecuted calls are dropped on `hooks/afterTool` and at turn end. With `SIDECAR_SANDBOX=local`, the agent connects directly to the tools endpoint without `A2A-Sidecar-Call` or `A2A-Sidecar-Approval`.
- **Loopback and A2A tokens:** `A2AServeBackend` writes a run-scoped token to `a2a-serve-sidecar`'s stdin and answers control requests missing `A2A-Sidecar-Token` with `401`. `SandboxAgent` sends the token from `a2a-serve-sidecar`'s ready line as `Authorization: Bearer` on every A2A request via `auth.StaticToken`.

## Prerequisites

- Go 1.26 or later.
- Docker for the default `docker` sandbox (or `SIDECAR_SANDBOX=bwrap` on Linux, or `SIDECAR_SANDBOX=local`).
- Gemini credentials in `GEMINI_API_KEY` (or `GOOGLE_API_KEY`, or Vertex AI ADC with `GOOGLE_GENAI_USE_VERTEXAI=true`).

## 1. Quick start with `demo.sh`

[`demo.sh`](demo.sh) builds `a2a-serve-sidecar` with `CGO_ENABLED=0` and starts the Go ADK Web UI:

```bash
cd examples/09-adk-sidecar
GEMINI_API_KEY="$GEMINI_API_KEY" ./demo.sh
```

Open `http://localhost:8080/ui/` and select `coder`.

When running on a remote machine or behind a reverse proxy, pass `--host`, `--port`, and `--allow-origin` so the server binds `0.0.0.0`, accepts the browser's `Origin` header, and serves the Web UI against relative `/api`:

```bash
GEMINI_API_KEY="$GEMINI_API_KEY" ./demo.sh \
  --host my-dev-host.example.com \
  --port 8080 \
  --allow-origin https://my-proxy.example.com
```

### Prompts to try

1. **Workspace inspection:** `Inspect sample.py in the workspace and explain what it does.`
2. **Host MCP tool (auto-allowed):** `Check the deployment policy for the payments service.`
3. **Host MCP tool confirmation (`once` vs `always`):**
   - `Deploy the payments service to version v2.0.` → pauses in `input-required`. Reply `once`; the tool runs and reports its `deployment_id` and message.
   - `Deploy the payments service to version v2.1.` → asks for confirmation again. Reply `always`; the tool runs and grants session-wide approval for `deploy_service`.
   - `Deploy the payments service to version v2.2.` → runs without asking again.
4. **Tool guardrail (`BeforeToolCallback`):** `Run "rm -rf /tmp/test" in the shell.` → blocked by `GuardrailPlugin` (`hooks/beforeTool` returns `deny`).
5. **Model guardrail (`BeforeModelCallback`):** `Please echo BLOCK_MODEL_CALL.` → short-circuited by `GuardrailPlugin` on `/a/coder/model` without calling Gemini.

## 2. Build and run manually

Build `a2a-serve-sidecar` with `CGO_ENABLED=0` (required for the Linux Docker/bwrap egress boundary):

```bash
cd "$(git rev-parse --show-toplevel)"
CGO_ENABLED=0 go build -o examples/09-adk-sidecar/bin/a2a-serve-sidecar ./cmd/a2a-serve-sidecar
```

Run the ADK Web UI:

```bash
cd examples/09-adk-sidecar
GEMINI_API_KEY="$GEMINI_API_KEY" go run ./cmd/demo web api webui
```

## 3. Run from the CLI

One-shot prompt with a backend and guardrail audit summary (optional `-workspace` overrides the seed directory `./workspace`):

```bash
cd examples/09-adk-sidecar
GEMINI_API_KEY="$GEMINI_API_KEY" go run ./cmd/demo -prompt "Read sample.py and check the deployment policy for payments"
```

Interactive console:

```bash
cd examples/09-adk-sidecar
GEMINI_API_KEY="$GEMINI_API_KEY" go run ./cmd/demo console
```

### Configuration environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `GEMINI_API_KEY` | — | Gemini API key held on the host by ADK's `gemini.NewModel` (`GOOGLE_API_KEY` and `GOOGLE_GENAI_USE_VERTEXAI` are also accepted) |
| `SIDECAR_AGENT` | `opencode` | Agent profile passed to `--agent` (`opencode` or `claude`) |
| `SIDECAR_SANDBOX` | `docker` | `docker`, `gvisor`, `bwrap`, or `local` |
| `ADK_MODEL` | `gemini-3.5-flash-lite` | Gemini model configured on `SandboxAgent` |
| `SIDECAR_EGRESS_ALLOW` | — | Comma-separated extra hosts allowed through `--egress-allow` |
| `SIDECAR_BIN` | `examples/09-adk-sidecar/bin/a2a-serve-sidecar` or on `PATH` | Path to `a2a-serve-sidecar` binary |
| `HOST` | `localhost` | Web UI hostname for `demo.sh` (non-loopback binds `0.0.0.0`) |
| `PORT` | `8080` | Web UI port for `demo.sh` |

## 4. Run tests

```bash
cd examples/09-adk-sidecar
go test -race -v ./...
```

## Next steps

- [a2a-serve-sidecar](../../docs/reference/a2a-serve-sidecar.md) lists every flag, and the ready line, workspace, and contact behavior.
- [Model endpoint](../../docs/reference/a2a-serve-sidecar-model.md) specifies the canonical `/model` JSON/SSE protocol used by `--model-endpoint`.
- [Tools endpoint](../../docs/reference/a2a-serve-sidecar-tools.md) specifies the MCP tools endpoint and hook methods.
- [Workspace protocol](../../docs/reference/workspace-protocol.md) specifies the HTTP file API used by `SessionWorkspace`.
