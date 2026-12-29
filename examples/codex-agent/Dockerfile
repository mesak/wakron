FROM debian:stable-slim
ARG AGENT_UID=1000
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git jq && rm -rf /var/lib/apt/lists/* \
 && { [ "$AGENT_UID" = 0 ] || useradd -M -d /home/agent -u "$AGENT_UID" agent; } \
 && mkdir -p /home/agent/login /workspace && chown -R "$AGENT_UID" /home/agent /workspace
# The whole package is needed: the codex program alone cannot run commands.
ARG VERSION=latest
RUN curl -fsSL https://chatgpt.com/codex/install.sh | HOME=/opt CODEX_HOME=/opt/codex CODEX_INSTALL_DIR=/usr/local/bin CODEX_NON_INTERACTIVE=1 CODEX_RELEASE="$VERSION" sh
COPY agent-run /usr/local/bin/agent-run
RUN chmod 755 /usr/local/bin/agent-run
USER $AGENT_UID
# /home/agent/login is a folder on the host, so the login survives a rebuild.
ENV HOME=/home/agent CODEX_HOME=/home/agent/login
WORKDIR /workspace
CMD ["sleep", "infinity"]
