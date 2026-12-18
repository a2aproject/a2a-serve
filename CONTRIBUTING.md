# How to contribute

We'd love to accept your patches and contributions to this project. This repository holds `a2a-serve`, which serves coding agents over A2A and runs as a command plugin of the [A2A CLI](https://github.com/a2aproject/a2a-cli).

## Ways to contribute

Code is only one way to help. The project grows through many kinds of contribution:

- **Request a feature.** Open a [feature request](https://github.com/a2aproject/a2a-serve/issues/new?template=feature-request.yml) to propose a new command or flag.
- **Report a bug.** File a [bug report](https://github.com/a2aproject/a2a-serve/issues/new?template=bug-report.yml) with steps to reproduce, your `a2a-serve` and `a2a` versions, and your OS.
- **Contribute code.** Fix a bug or build a feature: see the workflow below.
- **Improve the docs.** Clarify the README, the guides, or these guidelines.
- **Share feedback.** Tell us how you use the tool, what works, and what's rough: join our [Discord server](https://discord.com/invite/9UpukKSpRN) or open an issue.
- **Help the community.** Answer questions, help reproduce and triage issues, and review pull requests.

## Before you start

- Read our [Code of Conduct](./CODE_OF_CONDUCT.md). By participating, you agree to follow it.
- For a quick chat or to say Hi, reach out on our [Discord server](https://discord.com/invite/9UpukKSpRN).
- For anything actionable, open an [issue](https://github.com/a2aproject/a2a-serve/issues) or [pull request](https://github.com/a2aproject/a2a-serve/pulls).

## Conventional Commits

Commit messages and pull request titles follow the [Conventional Commits](https://www.conventionalcommits.org/) specification. PR titles are lint-checked. Choose the type and scope based on what you changed:

- **Code**: `feat:` for new behavior, `fix:` for bug fixes (e.g., `feat: add a schedule pause command`).
- **Doc files**: `docs:` for documentation.

## Contribution process

### Code reviews

We use GitHub pull requests for reviews. See [GitHub Help](https://help.github.com/articles/about-pull-requests/) for how to use them.

### Workflow

1. **Fork** the official repository to your own account.
2. **Sync** your fork with the latest changes from `main`.
3. **Create a feature branch** and make your changes there.
4. **Commit** using a Conventional Commits message.
5. **Open a pull request** from your feature branch to the official repository's `main` branch.
6. **Resolve feedback**: work with reviewers to address comments.

Be patient: reviewing and merging a pull request can take time.

### Pull request tips

A few checks run on every pull request. Follow these tips to pass them:

- Add tests for every new feature.
- Open an issue first, then link it in the PR. For example: `Fixes #123` or `Closes #123`.
- Use Conventional Commits for commit messages and PR titles.
- For code changes, run these before you push:

  ```sh
  go mod tidy -diff
  go build ./...
  go test -race ./...
  GOTOOLCHAIN=go$(go list -m -f '{{.GoVersion}}') \
    go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.11.4 run
  ```

  This runs the linter version of `.github/workflows/go.yaml` with the Go version of `go.mod`, as CI does. A linter built with an older Go refuses the module, and one run with a newer Go can't read its standard library.

### Code layout

The code has two sides. The core in [`core/`](core/) holds the public packages, which other projects can import. Each is a working object that is useful on its own:

- `core/a2aserve` serves a coding agent as an A2A agent, with one agent process per key. It describes the agents it can serve, the workspace each process gets and the tool rules, and runs the processes in Docker unless it gets another sandbox runtime. A workspace can be a host directory, a private copy, a private directory kept in step with an `fsys` tree at turn boundaries, or an `fsys` tree shown live. Its engine is `internal/agentrun`.
- `core/egress` decides the connections of a client by policy, or by a router of the embedder, and adds credentials to its requests.
- `core/sandbox` runs a command in isolation, in Docker or with bubblewrap, with its network through an egress endpoint, and shows it host directories, directories in memory, and `fsys` trees live, which the launcher of the sandbox mounts with FUSE.
- `core/fsys` is a file tree that a workspace can come from, in memory, in a host directory or served by another program over HTTP, with versions for conflict checks and a feed of changes.
- `core/approval` is the A2A wire format of the agent's questions and their answers, for the clients of an agent.
- `core/contact` lets the agent call other A2A agents, its contacts, through the server: it serves them on the agent API with the server's credentials, passes the hop count on, cancels the calls of a canceled turn, and hands approvals that contacts ask to the embedder. `contact.Static` is a fixed list of contacts whose cards it fetches on a period.

The core knows nothing of people, roles, config files, chats, networks or the CLI. Keys are opaque strings to it.

The frontend in `internal/` decides who calls and what they get. `internal/agentcfg` maps `config.yaml` to the core's inputs and words the errors with the flags and commands that fix them, and `internal/agentsrv` builds the agent with `a2aserve.New`, gives it its callers and hooks, and serves its A2A handler.

`internal/sidecar` is the command line of `a2a-serve-sidecar`, a second command plugin that serves an agent to a host process. It is built from the core alone, and `go test ./internal/sidecar/` fails when it imports a package that the core doesn't. `internal/sidecar/refhost` is a reference host that the tests use, and `sidecar/conformance` checks a host's endpoints, the reference host's by default.

Imports point from the frontend to the core. Among the public packages, `egress` and `fsys` come first, `sandbox` imports both, and `a2aserve` imports all three; `fsys` and `approval` import no other public package, `contact` imports `approval`, and no package imports `a2aserve`. `go test ./core/` fails when the core breaks these rules or imports a frontend package; the few internal packages the core may use, such as `internal/fsutil`, are listed in that test.

### Testing the egress containers of Docker Desktop on Linux

With Docker Desktop, an egress container forwards each agent container's connections to the server. `A2A_SERVE_SANDBOX_RELAY=1` gives containers on Linux one too, and the e2e tests then build its image from the work tree:

```sh
E2E_SANDBOX=docker A2A_SERVE_SANDBOX_RELAY=1 go test -tags e2e ./e2e/...
```

### Trying changes end to end

The tests drive a scripted ACP agent, `fakeacp`, which needs no Docker and no API key. Run a local build of the server with it to try a change by hand. Build a2a-serve with `CGO_ENABLED=0`, as releases are; the Docker sandbox runs it in the container to route the agent's connections through the server:

```sh
CGO_ENABLED=0 go build -o /tmp/a2a-serve . && go build -o /tmp/fakeacp ./internal/agentsrv/testdata/fakeacp
export PATH=/tmp:$PATH   # a2a runs the a2a-serve it finds on PATH
cd "$(mktemp -d)"
a2a-serve start acp --sandbox local --command /tmp/fakeacp --detach
a2a send -a "$(a2a-serve status --url)" hello   # "ask" requests an approval, "slow" streams until stopped
a2a-serve logs
a2a-serve stop
```

`internal/agentsrv/testdata/fakeacp/main.go` lists the prompts it understands. Building needs Go 1.26.

`internal/agentsrv/conformance_test.go` runs the conformance scenarios against `fakeacp`: a text turn, tool progress, approve, deny, always-allow, cancel mid-tool, follow-up in context, restart and resume, agent crash, and a queued concurrent task. To try a real agent without Docker:

```sh
a2a-serve start opencode --sandbox local --command "opencode acp"
```

[`examples/03-agentmesh-relay/demo.sh`](examples/03-agentmesh-relay/demo.sh) runs the Agent Mesh relay example end to end against `agentmesh-one`, with a token-joined flow and OIDC sign-in. `--tunnel cloudflare` adds public ingress, `--vertex-project <gcp-project>` uses Gemini on Vertex AI, and `--model` with `--openai-base-url` uses any OpenAI-compatible endpoint:

```sh
bash examples/03-agentmesh-relay/demo.sh --tunnel cloudflare
```

### Recording demos

[`tools/demo/`](tools/demo/SKILL.md) records the examples as asciinema casts, with browser steps as Playwright videos. `tools/demo/record.sh list` shows the scenarios, and `--fake` dry-runs one with `fakeacp`. Its `SKILL.md` covers setup on macOS and works as an agent skill.

### User-simulation testing

[`tools/sim/`](tools/sim/SKILL.md) runs a round of hands-on testing. Parallel agents start real agents from `origin/main` and act as an owner and other users. They report bugs in the server, the `a2aacp` bridge and the `a2a` CLI, and poor UX. `tools/sim/setup.sh --smoke` builds the run, and its `SKILL.md` covers the lanes, consolidating findings and filing issues. It works as an agent skill.

### End-to-end tests

`./e2e` drives the core user journeys the same way: serving and calling an agent, approvals, restarts, pairing callers, user isolation, agent contacts, webhook nodes, schedules, backups, the inspector, and creating and updating an agent from a recipe. Each test user gets its own `HOME`, set up with `a2a-serve doctor --fix`. The tests build `a2a-serve` and `fakeacp` and install the `a2a` CLI at `a2acli.MinVersion`; set `E2E_A2A_CLI` to the path of an `a2a` binary to skip the install:

```sh
go test -tags e2e ./e2e/...
```

The agents run with `--sandbox local`. Set `E2E_SANDBOX=docker` to run them in Docker, in an image the tests build from `fakeacp`. In Docker, only the tests marked with `dependsOnSandbox` run: those of how the agent process starts, crashes and restarts, what it sees, and how it reaches the server. Mark a new test of that kind. CI runs the suite both ways.

With `E2E_HARNESS` set to `opencode`, `copilot` or `agy`, the `TestHarness` tests run the real image of that agent in Docker against a scripted model that the tests serve, with no API key. Set `E2E_HARNESS_IMAGE` to test a local build of `internal/agentprofile/images/<agent>`. The nightly workflow runs them:

```sh
E2E_HARNESS=opencode go test -tags e2e -run '^TestHarness' -v ./e2e/...
```

Add a test there when a change affects a journey across commands or processes.

The e2e build of `a2a-serve` (`-tags e2e`) reads `A2A_SERVE_E2E_TELEGRAM_URL` and sends Telegram calls there. `TestTelegram` points it at the fake Bot API in `internal/messenger/telegram/telegramtest`, which plays a user who links as owner, chats, presses approval buttons and gets scheduled runs.

`TestTelegramLive` runs the same journey, but the fake forwards the bot's messages to the real Bot API. Telegram then checks their MarkdownV2 and buttons, and the messages appear in your chat with the bot. The fake still plays the user and never polls Telegram for updates, since a bot can't receive messages from another bot. To run it:

1. Create a bot with [@BotFather](https://t.me/BotFather) and send it `/start` from your account.
2. Find your chat ID: it is `message.chat.id` in the output of `curl "https://api.telegram.org/bot$TOKEN/getUpdates"`.
3. Run the test:

   ```sh
   E2E_TELEGRAM_BOT_TOKEN=$TOKEN E2E_TELEGRAM_CHAT_ID=<chat id> go test -tags e2e -run '^TestTelegramLive$' -v ./e2e/...
   ```

The nightly workflow runs it with the repository secrets `E2E_TELEGRAM_BOT_TOKEN` and `E2E_TELEGRAM_CHAT_ID`.

### Network providers

Networks other than Tailscale run in network providers, each a Go module of its own under [`providers/`](providers/), so the core `go.mod` has none of their dependencies. They build against this checkout through a `replace` in their `go.mod`. Run their tests from their directory:

```bash
cd providers/agentmesh && go test ./...    # downloads the pinned agentmesh-one
cd providers/slim && go run github.com/agntcy/slim-bindings-go/v3/cmd/slim-bindings-setup && go test ./...
```

The SLIM provider links the SLIM library with cgo. Its integration tests need a SLIM node: `docker compose up -d --wait` in [`examples/07-slim-network`](examples/07-slim-network/). To try a provider with a local build of `a2a-serve`, build it next to the binary, as release archives do:

```bash
go build -o /tmp/a2a/a2a-serve . && (cd providers/agentmesh && CGO_ENABLED=0 go build -o /tmp/a2a/netprovider-agentmesh .)
```

The [`netprovider`](netprovider/) package is the Go SDK and specifies the protocol with [the reference](docs/reference/network-providers.md); `netprovider/internal/loopnet` is a small provider that the core tests run. `go test ./netprovider/conformance -provider <absolute path> -url <network>` checks a provider in any language. A well-known provider gets a release archive per platform pinned in `internal/netinstall` once one is published.

### Documentation

The site at <https://a2aproject.github.io/a2a-serve/> is built from `docs/` and `examples/`; links between them are written the way GitHub resolves them. The command reference in `docs/reference/commands` is generated from the command definitions, and a test fails when it is out of date. Diagrams are Graphviz sources in `docs/graphs`.

```sh
go run ./internal/tools/gendocs      # after changing a command or flag
docs/graphs/render.sh                # after editing a diagram
pip install -r site/requirements.txt
site/build.sh serve                  # preview the site with live reload
```

## Releases

Releases are cut by [release-please](https://github.com/googleapis/release-please)
from the Conventional Commits on `main`: it keeps a release pull request up to
date, and merging it tags the release. [GoReleaser](https://goreleaser.com)
(`.goreleaser.yaml`) then attaches the binaries for Linux and macOS (Apple silicon) with
their checksums, puts the Agent Mesh network provider in each archive next to
`a2a-serve`, and opens a pull request with the Homebrew formula in the
`a2aproject/a2a-cli` tap. Try the build locally with
`goreleaser release --snapshot --clean --skip=publish`.
