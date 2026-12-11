# Harness image for `a2a-serve start opencode`. The server runs it as the host
# user with the workspace mounted at its host path and HOME=/home/agent.
FROM golang:1.26-bookworm AS a2a
ARG A2A_CLI_VERSION=latest
RUN CGO_ENABLED=0 GOBIN=/out go install -trimpath github.com/a2aproject/a2a-cli@${A2A_CLI_VERSION}

FROM node:22-trixie-slim
COPY --from=a2a /out/a2a-cli /usr/local/bin/a2a
# Many MCP servers of a project's .mcp.json start with uvx.
COPY --from=ghcr.io/astral-sh/uv:0.13 /uv /uvx /usr/local/bin/
RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates curl ripgrep openssh-client python3 \
 && rm -rf /var/lib/apt/lists/*
RUN npm install -g opencode-ai@latest && npm cache clean --force
# opencode installs its plugin package into each of its configuration
# folders at start, which takes minutes of CPU. The server gives the folders
# a package-lock.json that lists it, so opencode skips the install, and the
# plugins and tools of the agent home import the package from /node_modules.
RUN mkdir -p /opt/opencode-plugin \
 && npm install --prefix /opt/opencode-plugin --ignore-scripts --no-audit --no-fund "@opencode-ai/plugin@$(opencode --version)" \
 && npm cache clean --force \
 && ln -s /opt/opencode-plugin/node_modules /node_modules
RUN mkdir -p /home/agent && chmod 1777 /home/agent
ENV HOME=/home/agent
CMD ["opencode", "acp"]
