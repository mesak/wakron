#!/bin/bash
# Start a scheduler and one Claude container. Usage: up.sh [ENV_FILE]
set -e
here=$(cd "$(dirname "$0")" && pwd); bin=$(cd "$here/../../bin" && pwd)
export WAKEBELL_DIR=${WAKEBELL_DIR:-$HOME/wakebell-claude}
envf=${1:-$HOME/.config/wakebell/claude.env}
[ -r "$envf" ] || { echo "no token file: $envf (see save-token.sh)"; exit 1; }
mkdir -p "$WAKEBELL_DIR/config"
[ -e "$WAKEBELL_DIR/config/agents.yaml" ] || cat > "$WAKEBELL_DIR/config/agents.yaml" <<YAML
version: 2
agents:
  - id: claude
    container: wakebell-claude-agent
    user: "1000"
    workdir: /workspace
    command: ["/usr/local/bin/agent-run"]
    limits:
      min_interval: 30s
      max_runs_per_day: 12
      max_failures_per_day: 4
      default_timeout: 5m
YAML
nohup "$bin/wakebell" serve >> "$WAKEBELL_DIR/wakebell.log" 2>&1 &
sleep 1
a=$WAKEBELL_DIR/agents/claude
docker run -d --init --name wakebell-claude-agent --env-file "$envf" \
  -v "$a/schedule:/schedule" -v "$a/runs:/schedule-run" \
  -v "$a/status:/schedule-status:ro" -v "$bin:/schedule-bin:ro" wakebell-claude
tail -n 1 "$WAKEBELL_DIR/wakebell.log"
