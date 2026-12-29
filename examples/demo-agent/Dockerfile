FROM alpine:3
COPY agent-run /usr/local/bin/agent-run
RUN chmod 755 /usr/local/bin/agent-run && mkdir -p /home/agent/login /workspace
WORKDIR /workspace
CMD ["sleep", "infinity"]
