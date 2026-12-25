#!/bin/bash
# Run `claude setup-token` first, then paste its token here. Nothing is echoed.
f=~/.config/wakebell/claude.env
read -rsp "Token: " t; echo
[ -n "$t" ] || { echo "nothing saved"; exit 1; }
mkdir -p "$(dirname "$f")" && (umask 077; printf 'CLAUDE_CODE_OAUTH_TOKEN=%s\n' "$t" > "$f") && chmod 600 "$f" && echo "saved to $f"
