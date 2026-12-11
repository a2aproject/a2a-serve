# Review baseline

This page lists findings that past reviews considered and chose not to act on. Don't report them again unless the code changed in a way that makes them reachable or worse.

## Dropped findings

Each entry gives the finding and the reason it was dropped. Locations refer to commit `cb1c826`, except in entries marked "at `5bd409f`".

### Security

- **The inspector session cookie works across loopback ports** (`internal/agentsrv/inspector/inspector.go:145-171`). Exploiting it needs a hostile co-tenant on 127.0.0.1 who also lures the owner to a page.
- **The sandbox on Docker Desktop reaches `localsrv exec` on the host** (`internal/sandbox/docker.go:424`, `internal/localsrv/serve_exec.go:73-80`). It needs the developer test server running at the same time.
- **Wakes can be replayed within the 5-minute signature skew** (`internal/mailboxapi/signature.go:62-82`). Receivers can dedup on `envelope.id`. At most this needs a note in the docs.
- **Pairing codes are stored as unsalted SHA-256** (`internal/store/pairings.go`). A code has 40 bits and a 15-minute TTL, so the stored hash can't be brute-forced in practice.
- **`CloseQuestions` doesn't mark records closed.** This matters only for an agent that reuses tool-call IDs, and no supported agent does.
- **The control socket fallback in `$XDG_RUNTIME_DIR` or `/tmp` can be covered by a broad `--mount`** (`internal/agentdir/agentdir.go:152-162`). It needs a very long agent directory path plus an unusual mount.
- **A node can read another node's idempotent result before the ownership check** (`internal/agentsrv/nodes/nodes.go:377-389`). It needs the other node's task ID and idempotency key.
- **A private-network member can take over a gossip entry by copying another agent's card name** (at `5bd409f`: `internal/agentsrv/ads.go:128`, `internal/gossip/gossip.go:480-500`). Private-network members get this much trust in the access model.
- **`relay invite <name>` lets a removed node back in through a name it once published** (at `5bd409f`: `internal/relay/control/control.go:216-247`, now `letBack` in `internal/relay/meshbackend/service.go`). Inviting is an explicit action of the relay admin.
- **Backup extraction has no size or entry limits, and restores symlinks at any path** (at `5bd409f`: `internal/backup/snapshot.go:417-485`). Writing a snapshot needs the backup key.
- **`/n/{node}` answers 404 before authentication** (at `5bd409f`: `internal/agentsrv/nodes/nodes.go:274-285`). Node names have little value to an attacker.
- **Pairing-code failure limits apply per client, with no global cap** (at `5bd409f`: `internal/pairings/limiter.go:56-74`). A code has 40 bits and a 15-minute TTL.
- **The email channel trusts `Authentication-Results` with its authserv-id without tying it to the hop that added it** (at `5bd409f`: `internal/messenger/email/authres.go:201-214`). This is safe when the mail server strips foreign headers with its own authserv-id, as mail servers do. At most this needs a note in the docs.
- **Remote wake URLs may use plain http and follow redirects** (from #86). #118 already refuses redirects to private or local addresses and https-to-http downgrades. Requiring https would break working wake targets.
- **Mail doesn't have to name the agent's address in `To` or `Cc`** (from #86). Requiring it drops mail that reaches the agent through `Bcc` or a list, and replaying a signed mail needs a mail the sender addressed to someone else.
- **The owner role works over a linked email without an opt-in** (from #86). Email identity proves only the domain; the owner links the address on purpose. At most this needs a note in the docs.
- **The sandbox reaches the tailnet as the user's device** (from #86 and #354). Its connections leave through the host's Tailscale node, so this agent and the user's other agents give it the owner role. The private network is a network of the user's trusted devices. The fix belongs in the sandbox, which #17 cuts off from the tailnet and the LAN. A fix in the receiving agent takes the owner role away from the user's machines that run agents and breaks the examples, so #371 was reverted. Since #17 the Docker sandbox reaches the tailnet only where the egress boundary doesn't apply: a build with cgo, Docker Desktop without the relay image, `--egress unrestricted` or an allowed tailnet host.
- **A public contact or webhook whose name resolves to a private address on the very first connection is trusted as private** (from the review of #690: `internal/egressrules/egress.go`, `guard.dial`). The guard decides at the first TCP connection, before TLS. It needs the contact's owner to control its DNS and a private host on the port, and TLS still limits the reach to private hosts with certificates for the names the card or redirects use. Deciding after the first response changes the transport type that every caller uses.
- **Which contacts and webhooks were found public is kept in memory, so a restart decides again at the first connection** (from #692). The server keeps one transport per origin and remembers the origins found public, so rebuilding a client doesn't reopen the guard; removing or adding a contact again clears it. Rebinding at a restart needs the same first-connection timing as the entry above. Storing the decision needs a migration of contacts and nodes, and the owner couldn't clear a stored decision when a contact moves to the private network.
- **Contact names that differ only in case share one cached client** (from the review of #692). The client is rebuilt when the other contact is called, and never serves the wrong contact. Such names are rare, and the agent calls contacts by name without case.
- **An `--egress-allow` suffix rule can resolve to private addresses** (from #373), so `*.nip.io` can reach the LAN. Suffix rules for internal domains, such as `*.corp.example`, are a common way to allow a corporate or LAN domain, and the owner writes the rule.
- **The internet mode tells the sandbox whether a name resolves** (from #373): `resolve-failed` for a missing name, `resolved-address-denied` for a private one. This is consistent with the internet mode, where the sandbox can look names up anyway.
- **`status` suggests an `--egress-allow` rule for a destination the agent picked** (from #373). The values are normalized names and parsed addresses, and the owner decides whether to run the command.
- **Removing an inject rule with `config edit` keeps its secret in `secrets:`, so the agent gets the secret in its environment** (from #16). `config unset inject-header` and `inject-model-key`, and a `config set` that replaces a rule, drop the secret. In `config edit`, the secret stays visible in the `secrets:` list of the same file, and the edit is the owner's explicit change.
- **The agent instructions of every container list all inject hosts and the names of their variables** (from #377), also to members whose sandbox rule doesn't give the secret. The note names no values, and the instructions are shared between the owner's and the members' containers.
- **The agent can spend an injected key on its host, and a host that echoes request headers shows the key to the agent** (from #16). The server adds the key only to the inference endpoints of model providers. A key with a spending limit of its own covers the rest, as `docs/guide/secrets.md` says.
- **A process on one of the user's own tailnet devices acts as the owner.** The access model trusts the user's devices. A compromised device is out of scope.
- **Tailnet members get the member role by default, so they run tools and approve their own tool calls.** Setup on a trusted network takes no extra steps. `--private-allow-incoming paired` and `--deny-tools` narrow it.
- **A member can send the hop and caller headers itself and pose as many people behind it** (at `b830110`: `internal/auth/auth.go:296-298`, `internal/agentsrv/caller_homes.go:44-95`). The calling agent and the called agent then evict the homes and `own` copies of other people behind that agent, and one member can hold most of the member processes. Members are trusted and don't forge headers. `docs/reference/limits.md` says a new person can take a home.
- **The config mask and home locks cover only the files of opencode and Claude Code** (at `b830110`: `internal/project/skills.go:35-40`, `internal/harness/homelock.go:33-34`). An agent started with `--command` that reads other config files doesn't get them hidden. Those are the supported agents, and the docs don't suggest a command that reads other files.
- **Defaults give trusted callers broad access** (from #355). Pairings and private-network members get what the owner's agent gets unless a rule narrows it. Only guests start narrowed. Ease of setup outweighs least privilege for callers the owner chose.
- **Values passed with `--secret` are readable inside the sandbox.** The docs say so, and #16 tracks keeping model keys on the server.
- **With `--sandbox local`, secrets and storage rules don't confine the agent.** Local mode runs the agent on the host as the user, and the docs say so. At most the output needs to say that a rule doesn't apply there.
- **A member can send `X-A2A-Serve-Hops` and `X-A2A-Serve-Caller` and pose as a calling agent with several people behind it** (from #407, at `d6b2c44`: `internal/auth/auth.go:295-298`). Each invented caller gets an agent process and a home, so one member can hold most of the member processes and a lot of disk. Members are trusted callers, and the limit of 8 unfinished tasks per pairing and of 32 caller homes per pairing bounds it.
- **Many callers with private workspace copies can fill the disk** (from #355). Sizing the shared directory and the disk is the owner's job. The copy cap and its error are enough.
- **A recipe's relative mount source can leave the recipe, such as `../../.ssh`** (from #457). A recipe can already mount any absolute or `~` path. The review shows the host path the agent mounts and marks read-write mounts, and the user confirms it.
- **In a group chat, any linked member can answer the owner's form questions and `/stop` the owner's task** (from the release review at `3890ffe`). Tool approvals still need the starter or an owner. The people in a group chat share its conversation, and the owner chose to link them.
- **A member's schedule made in a group chat keeps running there after the member leaves the chat** (from the review of #483). A run checks the member's role, not their place in the chat. The run still gets only the member's sandbox, its prompt is fixed, and the owner or the member can remove it.

- **A well-known network provider downloaded into the data directory isn't checked against its pin on every start** (`internal/netinstall/netinstall.go`, `local`). The pin is the archive's checksum, checked at download; the installed binary is as writable to the user as `a2a-serve` itself, which runs it. Bundled providers next to `a2a-serve` have the same trust as the server binary.
- **Guests share one container and home, so one guest's transcripts sit in the home another guest's agent uses** (from the review at `cb010cd`: `agentkey.Of`). The transcripts are outside the workspace, and Claude Code and opencode ask before they read there; guests' approvals go to owners. At most this needs a note in `docs/advanced/security.md`.
- **`a2a-serve-sidecar` checks this machine's kernel for the `a2a-serve-live` AppArmor profile when Docker's socket is a Unix socket** (from #610: `internal/sandboxrt/apparmor.go`, `LiveDockerAppArmor`). With a daemon in a VM behind a forwarded Unix socket, such as Colima on an AppArmor host, the refusal asks to load the profile on the host. It fails safe, never runs unconfined, and the docs say to load the profile where the daemon runs.

- **`tool:<server>.<tool>` rules don't match Copilot's MCP tool calls, and `ProxyWithApprovals` rejects Copilot `tools/call` requests with 403 when `beforeTool` is enabled** (from the review of the copilot profile: `internal/toolrules/call.go`, `internal/sidecar/hosttools/hooks.go`). Copilot titles its permission request with the bare tool name, which replaces the `<server>-<tool>` title of its tool call when a2a-go merges them, so the server name is lost. A fix needs a2a-go to keep the first title. The docs name the limitation and point to the `other` kind.
- **Host tool approvals bind `(contextID, toolName)` without binding `call.input` arguments** (`internal/sidecar/hosttools/approvals.go`, `internal/sidecar/hosttools/endpoint.go`). `opencode` sends `call.Input == nil` for MCP tools in ACP permission requests, so #665 broke approved MCP tool calls and was reverted in #667. Argument binding is deferred until agents consistently include `rawInput` in MCP permission requests.
- **Copilot's managed settings don't apply with `--sandbox local`, with `--sandbox bwrap --egress unrestricted`, or with an `--image` that lacks them** (from the review of the copilot profile). Copilot reads them only from a file that root owns. The image has one, and bubblewrap gets the server's file as root behind its launcher; without the launcher, the file shows the host user. Installing the file from the launcher would cover more cases and is left for later. The server sends the messages of callers other than the owner after a text block, so they can't run Copilot's slash commands, and the owner's agent can already change its own home.
- **Antigravity CLI runs the hooks in the owner's agent home, and a `PreToolUse` hook can approve a tool call without the server** (from the agy profile: `internal/agentprofile/agy.go`). Antigravity reads admin settings only for business accounts, so an API-key agent has no setting that turns hooks off. The agent writes outside its workspace or runs a command only after an approval, the homes of members and guests are locked and their hooks reset, and the owner's agent can already change its own home, as with opencode. The docs name the limitation.
- **Antigravity CLI writes files in its temporary folder without asking, also when the workspace is in it** (from the agy profile). Its `ask` rules don't apply there. Workspaces under `/tmp` are rare outside tests, and the docs say to keep the workspace out of it; the e2e tests move `TMPDIR`.
- **Antigravity CLI's slash commands over ACP aren't limited to the owner** (from the agy profile). Unlike Copilot, it runs no client commands from a prompt over ACP: the commands it offers are skills, such as `/goal` and `/schedule`, which a caller can also ask for in plain words, and `/permissions` or `/add-dir` reach the model as text.
- **The memory limit of the private configuration folders of a live workspace applies per process** (from the fix of #701: `internal/fsysmask/fsysmask.go`). Each process of a pool gets its own 1 GiB, so a pool of N processes can hold N GiB outside the containers' memory limits. Live workspaces come from `a2aserve.Live` and `a2a-serve-sidecar --workspace-sync live`, which runs one process, and the pools of the server cap their processes. An embedder that runs many processes on a live workspace sets `LiveOptions.PrivateDirsOnDisk`.

### Correctness

- **A first request right after a restart can have its new task failed by `FailUnfinished`** (`internal/agentsrv/nodes/nodes.go:141-152`). The window is narrow and the impact is low.
- **The inspector lists at most 100 pending approvals** (`internal/agentsrv/inspector/inspector.go:271`). This is cosmetic at the expected load.
- **A failed backup can delete another backup's snapshot taken in the same second** (at `5bd409f`: `internal/backup/backup.go:99-117`). It needs two backups in the same second and a failure of one.
- **Restore doesn't fsync the restored files before it reports success** (at `5bd409f`: `internal/backup/snapshot.go:485`). It needs a crash right after the restore.
- **Migrations read the schema version outside their transaction** (at `5bd409f`: `internal/store/store.go:519`). The offline CLI opens the database only while the server is stopped.
- **One-time `--at` schedules skip the 5-minute minimum between runs** (at `5bd409f`: `internal/schedulesvc/schedules.go:59-62`). A one-time schedule runs once, and the cap of 50 schedules still holds.
- **Nothing caps the open watches of calls to other agents** (from the release review at `3890ffe`: `internal/agentsrv/agentproxy/harness_proxy.go:555-583`). Each call that doesn't finish at once keeps a poller for up to 7 days. Reaching many of them takes a misbehaving model, and the per-caller task limits bound the calls a person starts.
- **A failed scheduled backup waits a full interval before it tries again** (from the review at `cb010cd`: `internal/agentsrv/backups.go:96`). `status` shows the error, and `a2a-serve backup now` takes one at once.
- **The retry state of a refused recurring schedule lives in memory, so a restart drops it** (from the review at `cb010cd`). The failure stays recorded as the schedule's last error, and the next run retries.
- **The SLIM node readiness check passes if another process already listens on its port** (from the review at `cb010cd`: `internal/relay/slimbackend/backend.go`). It needs a port race right at start.
- **`stop` during the restart gap of a crash-looping service prints "not running"** (from the review at `cb010cd`). It's rare, and the fix of #565 that stops through the service manager covers it.

- **A running agent on a network provider sends a new description to the network only at its next start** (from #564). `config set --description` reports the description as waiting for a restart. A provider protocol method that updates the description is deferred.

- **`doctor` doesn't check that the `a2a` binary is outside a directory that holds the home directory, which a bubblewrap start refuses** (from the review of #685: `internal/doctor/cli.go`, `checkA2A`). The `a2a` check runs outside any agent and doesn't know its sandbox, and an `a2a` binary directly in the home directory is rare. Start's error names the fix.

### Performance

- **`GET /mailbox/api/inbox` loads the whole task of each listed wake to read its message** (from #697: `loadMessages` in `internal/agentsrv/nodes/nodes.go`). The inbox lists at most 200 wakes, each task is read once per request, and the members' request limits bound how often a node asks. The inbox no longer keeps message bodies in memory, which was the larger cost. Reading one message needs a store query over event and snapshot JSON.
- **The event bus subscription queue has no bound** (`internal/agentsrv/executor.go:504-533`). The length of one task bounds it.
- **The `localsrv` test servers keep tasks and output in memory.** They are for development only.
- **SQLite `auto_vacuum` is off.** SQLite reuses freed pages, so the file stops growing after the first prune.
- **`trimGuestBlobs` scans the tasks table in a write transaction after each finished guest task with attachments** (from the review at `cb010cd`: `internal/store/blobs.go:250`). It costs tens of milliseconds at the expected task counts.

### Architecture and developer experience

- **The `schedule` package imports `pflag`** (`internal/schedule/schedule.go:27,150`). The CLI and the in-sandbox schedules command share the flag definitions on purpose.
- **Some package and type names differ from the names in the architecture doc**, for example `harness` for "Sandbox" and `HarnessProxy` in `agentproxy`. The packages extracted in #80 (`messenger`, `agentproxy`, `schedules`) follow the doc, and renaming the rest is churn without a change in behavior.
- **The secret-value help paragraph repeats on several commands, and durations print in Go format such as `5m0s`.** This is help-text polish.
- **Caller-side `pair` commands could move under their own noun.** This is a redesign preference. The exit-code inconsistency is tracked in #81.
- **`start <agent>` takes only the core settings, and `config set` takes all of them.** The split is deliberate. Operational settings, such as auth keys, backups and resource limits, are set with `config set`.
- **`config set` with no flags exits 0.** It changes nothing, so success is the right result.
- **`backup` takes `--deadline`, and other commands take `--timeout`.** The two flags mean different things. `--timeout` bounds each call to the running agent, and `--deadline` bounds the whole command.
- **`restart`, `config set --restart` and `config unset --restart` all restart the agent.** The flags apply a change and restart in one step, and each form is documented.
- **A2A request bodies have a 30-second idle timeout and no total read deadline.** #115 chose this.
- **`card-skills` can be set only with `config edit`, and `config unset` can clear it.** `docs/reference/configuration.md` documents this.
- **The guests' home directory and stored IDs keep the name `anonymous`** (from the role rename: `state/home-anonymous`, `auth.GuestID`, `agentkey.Guest`). Tasks, conversations, ACP sessions and existing agent directories store them. Renaming them needs a migration of each and changes no behavior.
- **Hints that name a command leave out `--dir`, even when the user passed it** (from #454: ``run `a2a-serve stop`, then `a2a-serve start --service` ``). The hints work as printed in the agent directory, where users run them, and the other hints about the user's own agent are written the same way. Only a hint about another agent names its `--dir`.
- **`backup restore` without `--snapshot` restores the newest snapshot of any agent in the destination** (from the review at `cb010cd`: `internal/backup/backup.go:168-169`). Decided in #554: the default stays, and `docs/guide/backups.md` documents one destination prefix per agent. A shared destination needs `--snapshot`.
- **Agent Mesh peers see a new `--description` only after a restart** (from the review at `cb010cd`: `internal/agentsrv/netsetup.go:60-66`). A network provider method that updates the description changes the provider protocol, so it's deferred. #564 reports the setting as waiting for a restart instead.
- **`disable-mcp` is live, but open sessions keep the MCP server.** The docs say it applies to the next conversation.
- **`Dir.Init` runs before the server takes the lock** (from the review at `cb010cd`: `internal/agentsrv/server.go:378`, `internal/agentctl/manager.go:105`). It is an idempotent `mkdir` plus an `O_EXCL` `.gitignore` write, and the lock file needs the directory.
- **`agentdir` imports `sandbox`, `egress`, `netinstall` and `speech`** for setting validation and defaults. There is no cycle and no drift, and #498 covers the coupling.
- **`agentctl.messengerKinds` repeats `agentdir.MessengerKinds`** (at `cb010cd`: `internal/agentctl/apply.go:378`). The lists are identical, and nothing has drifted.
- **A contact added while the agent is stopped is stored as `direct`, even for a private-network URL.** The call still reaches the contact with its token, and the identity difference falls within the trust of the user's own devices.
- **The owner's schedules made with the CLI skip the 5-minute minimum between runs.** `schedulesvc.AgentLimits` applies to the agent only, on purpose.
- **Embedders of `core/sandbox` get the `a2a-serve-live` profile text only from `a2a-serve-sidecar apparmor-profile`** (from #610). Exporting it would add public API for a file that users load once with `apparmor_parser`, and the `ServedAppArmor` doc names the command.

### User simulation

These came from the user-simulation round at `9341d2f`, and their locations refer to that commit. They are wording or output polish with no lost work and no wrong instruction, or the behavior is intended.

- **`start` with no key for the model's provider starts, and the first task fails.** This is the design from #174. The start banner, `doctor` and the failed task all name the missing key.
- **`start --quiet` still prints the status block** (`internal/cli/start.go:27`). The flag hides only the image pull and build output, as its help says.
- **An answer to a finished task shows the raw state enum, such as `TASK_STATE_COMPLETED`** (`internal/a2aerr/a2aerr.go:89-97`). The message is still clear enough to act on.
- **The per-caller limit of 8 unfinished tasks gives two different refusal texts** (`internal/a2aerr/a2aerr.go:188-189`, `internal/agentsrv/server.go:213`). Both tell the caller to wait.
- **`config set --restart` prints "restart to apply" before it restarts** (`internal/cli/config.go:90`). It's a cosmetic message order.
- **`config unset --description` gets only the generic "unknown flag" hint.** `unset` takes setting names, and the help shows them.
- **`doctor` has no `--timeout` and waits 60 s on a frozen server** (`internal/doctor/agent.go:414`). A frozen server is rare, and the default timeout bounds the wait.
- **`schedule run` points to `logs`, which doesn't name the schedule** (`internal/cli/schedule_run.go:41`), **and a long invalid schedule name is echoed in full without the 64-character limit** (`internal/schedule/schedule.go:38-44`).
- **The `status` hint to turn on a recipe's optional MCP server doesn't restore the mount it needs** (`internal/cli/status.go:269`). It rests on one run that never started the real server.
- **Inspector approval cards don't say who started the task** (`internal/agentsrv/inspector/pages.go:69`). The conversation page shows it.
- **The question for an edit or a fetch doesn't name the action.** #167 tracks the question format.
- **`recipe --yes` reports one missing variable per run** (`internal/cli/recipe.go:437-445`). Each run names the variable and the flag that sets it.
- **`pair invite --webhook -o json` prints a zero `created` time for the new node** (`internal/pairings/pairings.go:240-252`). `pair get` shows the real time.
- **In an agent-to-agent call, the caller's agent may run `a2a send --task-id <callee task> once` itself.** That is model behavior. The callee's real approval reaches the user as its own task.
- **A failed task drops the JSON-RPC `error.data` of the agent's ACP error from the text callers see** (from #687, `internal/agentsrv/executor.go:139-160`). #211 chose this: callers get the agent's message, and the server logs the full error with the task ID as `the agent failed the turn`, which the owner reads with `a2a-serve logs`.
- **Polish from the review at `cb010cd`:** `pair list` outside an agent directory fails with a hint, as documented. `pair invite -o json` gives `code` as a string and `pair set --rotate -o json` as an object. The `local` pairing shows `LAST USED never`. Rerunning `start claude --secret KEY` in a new shell asks for the stored key again, and later runs are `a2a-serve start` per the docs. The doctor detail reads `unknown command "serve" for "a2a"` (`internal/doctor/cli.go:118`).

### User testing

These came from the user testing in the release review at `3890ffe`, with opencode on Gemini.

- **Starting opencode writes empty `opencode.json`, `opencode.jsonc`, `.opencode/` and `.mcp.json` into the workspace, and git lists them as untracked** (`internal/harness/configmask.go:85-89`). The sandbox mounts its masks over them; without the files, Docker would create them as root and the agent could create them in a running container. They hold `{}` and change nothing.
- **An MCP tool call of the example 04 agent hung once, and the task stayed working for more than 5 minutes.** The server had approved the call, and mcp-grafana answered the same call at once when asked directly. The next run of the same question finished in 24 seconds. The stall guard ends such a turn after an hour.
