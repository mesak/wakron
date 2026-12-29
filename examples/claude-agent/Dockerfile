FROM debian:stable-slim
ARG AGENT_UID=1000
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git jq && rm -rf /var/lib/apt/lists/* \
 && { [ "$AGENT_UID" = 0 ] || useradd -M -d /home/agent -u "$AGENT_UID" agent; } \
 && mkdir -p /home/agent/login /workspace && chown -R "$AGENT_UID" /home/agent /workspace
COPY agent-run /usr/local/bin/agent-run
RUN chmod 755 /usr/local/bin/agent-run
USER $AGENT_UID
# /home/agent/login is a folder on the host, so the login survives a rebuild.
ENV HOME=/home/agent CLAUDE_CONFIG_DIR=/home/agent/login PATH=/home/agent/.local/bin:/usr/local/bin:/usr/bin:/bin DISABLE_AUTOUPDATER=1
ARG VERSION=stable
RUN curl -fsSL https://claude.ai/install.sh | CLAUDE_CONFIG_DIR=/tmp/install bash -s "$VERSION"
WORKDIR /workspace
CMD ["sleep", "infinity"]
