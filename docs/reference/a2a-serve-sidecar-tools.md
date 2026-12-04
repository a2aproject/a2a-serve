# a2a-serve-sidecar tools endpoint

This page specifies the tools endpoint that a host gives `a2a-serve-sidecar` with `--tools`, and the hook methods that `a2a-serve-sidecar` calls on it, for authors of hosts in any language.

> [!NOTE]
> `a2a-serve-sidecar` is new and planned for the next release. This protocol may still change.

## Endpoint

The tools endpoint is an [MCP](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#streamable-http) server over streamable HTTP. Over loopback `http://`, every request to the endpoint carries the host's token in `A2A-Sidecar-Token`; see [Loopback authentication](a2a-serve-sidecar.md#loopback-authentication). `--tools` takes one of:

| Value | Endpoint |
| --- | --- |
| `http://host:port/path`, `https://...` | The URL, with its path and query |
| `unix:///path/to.sock` | HTTP on the Unix socket, with the MCP endpoint at `/` |

Every new agent session gets the endpoint as the MCP server `host`. The agent names its tools as it names other MCP tools: `host_echo` in opencode, `mcp__host__echo` in Claude Code, `host-echo` in Copilot, `mcp_host_echo` in Antigravity CLI.

In a Docker sandbox, the agent reaches the server at `http://tools.sidecar.internal` with the path of the URL. `a2a-serve-sidecar` sends these requests to the endpoint with the endpoint's own host in `Host` and the query of the URL, so the sandbox needs no port of the host machine and never sees the query. It answers requests to other paths with 403, and methods other than `POST`, `GET` and `DELETE` with 405, without sending them. With `--egress-proxy`, these requests don't reach the egress proxy. With `--sandbox local`, the agent connects to the URL itself, so `--tools` must be an `http://` or `https://` URL there. The agent then gets the host's token in the headers of the MCP server `host`.

## Origin

The agent and `a2a-serve-sidecar` both reach the endpoint, so `a2a-serve-sidecar` marks who sent each request in the `A2A-Sidecar-Origin` header:

| Value | Sender |
| --- | --- |
| `a2a-serve-sidecar` | The session of `a2a-serve-sidecar` itself, which sends the hooks |
| `sandbox` | The agent in a Docker sandbox. `a2a-serve-sidecar` drops the `A2A-Sidecar-` headers that the agent sends, in any spelling, and sets this one. |

Accept `hooks/*` only with `A2A-Sidecar-Origin: a2a-serve-sidecar`, and answer the others with 403, so that the agent can't decide its own tool calls or report made-up results. With `--sandbox local`, the agent connects to the endpoint itself and can send any header, so the header doesn't tell it from `a2a-serve-sidecar`.

## Context

Requests from the agent carry the A2A context of its process in `A2A-Sidecar-Context`, and the task of the turn in progress in `A2A-Sidecar-Task`. Use them to run a tool call for the right caller, such as the session that sent the task. `A2A-Sidecar-Task` is missing between turns. Both are missing for the process that `a2a-serve-sidecar` starts to check that the agent starts.

When the host advertises `beforeTool`, `a2a-serve-sidecar` allows a sandboxed `tools/call` through only for a call approved by `hooks/beforeTool` or by the caller, answers unapproved calls with 403, sends the approved call's ID in `A2A-Sidecar-Call`, and sends the approval scope (`once` or `always`) in `A2A-Sidecar-Approval`. A one-time approval (`allow` or `once`) sends `once` and covers one `tools/call`; a session approval (`always`) sends `always` and reuses the first approved call's ID for later calls to that tool in the same context.

With `--sandbox local`, the agent connects to the endpoint itself, sends `A2A-Sidecar-Context` from the headers of the MCP server `host`, and sends no `A2A-Sidecar-Task`, `A2A-Sidecar-Call` or `A2A-Sidecar-Approval`. Since the agent can send any header there, trust it only as much as the agent.

## a2a-serve-sidecar's session

At start, `a2a-serve-sidecar` probes the endpoint with a stateless `server/discover` request using MCP `2026-07-28` (`Mcp-Protocol-Version: 2026-07-28`, `Mcp-Method: server/discover`, and the SEP-2575 `_meta` fields `io.modelcontextprotocol/protocolVersion`, `io.modelcontextprotocol/clientCapabilities`, and `io.modelcontextprotocol/clientInfo` with `name` `a2a-serve-sidecar`). It doesn't start when the endpoint doesn't answer.

The `server/discover` result lists the supported versions and says which hooks the host answers:

```json
{
  "supportedVersions": ["2026-07-28"],
  "capabilities": {
    "tools": {},
    "experimental": {"a2a-sidecar/hooks": {"beforeTool": true, "afterTool": true}}
  }
}
```

When `supportedVersions` includes `2026-07-28`, `a2a-serve-sidecar` runs stateless: it sends no `initialize`, no `notifications/initialized`, no `Mcp-Session-Id`, and no `DELETE`, and attaches `Mcp-Protocol-Version: 2026-07-28`, `Mcp-Method`, and the SEP-2575 `_meta` fields on calls. If the endpoint doesn't support `2026-07-28` `server/discover`, `a2a-serve-sidecar` falls back to a legacy `initialize` and `notifications/initialized` session (sending `Mcp-Session-Id`, renewing once on 404, and ending the session with `DELETE` when it stops).

Without `a2a-sidecar/hooks`, `a2a-serve-sidecar` calls no hook. Answers can be `application/json` or a `text/event-stream` that carries the answer as one of its events. [Limits](limits.md#a2a-serve-sidecar) has the size and time limits.

## hooks/beforeTool

`a2a-serve-sidecar` sends this request when the agent asks permission for a tool call:

```json
{"jsonrpc": "2.0", "id": 7, "method": "hooks/beforeTool", "params": {
  "context": "7f3c...",
  "task": "91ad...",
  "call": {"id": "toolu_01", "kind": "execute", "title": "go test ./...", "command": "go test ./...", "mcp": null, "input": {"command": "go test ./..."}}
}}
```

| Field | Value |
| --- | --- |
| `context`, `task` | The A2A context and task of the call |
| `call.id`, `call.title` | The agent's ID and description of the call |
| `call.kind` | The ACP tool kind: `read`, `edit`, `delete`, `move`, `search`, `execute`, `think`, `fetch` or `other` |
| `call.command` | The shell command of an `execute` call, or `null` |
| `call.mcp` | `<server>.<tool>` for a tool of an MCP server, such as `host.echo`, or `null` |
| `call.input` | The call's raw input as the agent sent it, omitted when absent or past the [limit](limits.md#a2a-serve-sidecar) |

The result decides the call:

```json
{"jsonrpc": "2.0", "id": 7, "result": {"decision": "deny", "message": "run the tests with make test"}}
```

| `decision` | Effect |
| --- | --- |
| `allow` | The agent runs the call once. |
| `deny` | The agent gets a rejected call. ACP has no field for a reason, so the agent doesn't see `message`; `a2a-serve-sidecar` logs it on stderr. |
| `ask` | The A2A task waits in `input-required`, and the A2A caller answers as [Approval Messages](approval-messages.md) describes. |

A hook that fails denies the call: an error, an answer after the timeout, or a result without a valid `decision`.

The hook sees the calls that the agent asks permission for. `a2a-serve-sidecar` configures opencode to ask before every tool but those that only read the workspace, such as `read`, `grep` and `list`, and before every MCP tool. Claude Code asks before edits, web requests, MCP tools and the shell commands that its default mode asks about. Copilot asks before edits, web requests, MCP tools and the shell commands that aren't read-only, and names an MCP tool in its permission request by the tool's name alone, such as `echo`. Antigravity CLI asks before file writes, web requests, MCP tools, shell commands and reads outside the workspace.

> [!NOTE]
> TODO: Because Copilot omits the `host` server prefix in permission requests, `a2a-serve-sidecar` currently rejects Copilot's `tools/call` requests with `403` when `beforeTool` is enabled. Preserving the server prefix for Copilot is planned.

## hooks/afterTool

`a2a-serve-sidecar` sends this request for each tool call that the agent reports as completed or failed:

```json
{"jsonrpc": "2.0", "id": 8, "method": "hooks/afterTool", "params": {
  "context": "7f3c...",
  "task": "91ad...",
  "call": {"id": "toolu_01", "kind": "execute", "title": "go test ./...", "status": "completed", "output": "ok  ./...", "truncated": false}
}}
```

`call.mcp` is `<server>.<tool>` for a tool of an MCP server, such as `host.echo`, and is omitted for other calls. `output` is the text content that the agent reported for the call, or its raw output when it reported no text. `truncated` is set when `a2a-serve-sidecar` cut it. Answer with an empty result object:

```json
{"jsonrpc": "2.0", "id": 8, "result": {}}
```

`a2a-serve-sidecar` sends the requests in order, one at a time, and drops them when too many wait.

## Check an endpoint

The conformance suite checks a tools endpoint in any language: `server/discover` (or legacy `initialize`), the hooks it advertises, and that it refuses them from the sandbox.

```console
$ go test ./sidecar/conformance -tools unix:///run/host/tools.sock
```

The reference host in [`internal/sidecar/refhost`](https://github.com/a2aproject/a2a-serve/tree/main/internal/sidecar/refhost) serves one tool, `echo`, and the hooks. It also serves an egress proxy on the same socket. Run it to try `--tools` by hand:

```console
$ go run ./internal/sidecar/refhost/cmd/refhost --listen unix:///tmp/host.sock --deny 'rm *'
unix:///tmp/host.sock
```
