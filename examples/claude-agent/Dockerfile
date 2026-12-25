FROM debian:stable-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1000 agent && mkdir /workspace && chown agent /workspace
USER agent
# Same version as on the host.
RUN curl -fsSL https://claude.ai/install.sh | bash -s 2.1.358
ENV PATH=/home/agent/.local/bin:/usr/local/bin:/usr/bin:/bin DISABLE_AUTOUPDATER=1
COPY agent-run /usr/local/bin/agent-run
COPY CLAUDE.md /workspace/CLAUDE.md
WORKDIR /workspace
CMD ["sleep", "infinity"]
