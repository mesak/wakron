#!/bin/bash
# install.sh against locally built archives, in a throwaway home with a stand-in systemctl.
set -eu
cd "$(dirname "$0")/.."; [ -n "${SKIP_BUILD:-}" ] || deploy/package.sh
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
mkdir -p "$t/rel/latest/download" "$t/rel/download/v9.9.9" "$t/stub" "$t/home dir"
cp dist/* "$t/rel/latest/download/"; cp dist/* "$t/rel/download/v9.9.9/"
printf '#!/bin/sh\necho "$*" >>"%s/calls"\n[ "$2" != is-active ]\n' "$t" >"$t/stub/systemctl"; chmod +x "$t/stub/systemctl"
run() { env -u XDG_DATA_HOME -u XDG_CONFIG_HOME HOME="$t/home dir" PATH="$t/stub:$PATH" WAKRON_RELEASES_URL="file://$t/rel" "$@"; }
S="$t/home dir/.local/share/wakron"; ok() { echo "ok: $1"; }; bad() { echo "FAIL: $1"; exit 1; }

run sh <install.sh >/dev/null
for b in wakron wakron-check wakron-exec; do [ -x "$S/bin/$b" ] || bad "missing $b"; done
"$t/home dir/.local/bin/wakron" --help 2>&1 | grep -q 'wakron serve' || bad "wakron does not run"
[ ! -e "$t/calls" ] || ! grep -q enable "$t/calls" || bad "service without --service"; ok "install"

ino=$(stat -c %i "$S/bin"); run env WAKRON_VERSION=v9.9.9 sh <install.sh >/dev/null
[ "$ino" = "$(stat -c %i "$S/bin")" ] || bad "bin folder replaced"; ok "update keeps the mounted folder"

sum=$(sha256sum "$S/bin/wakron"); echo x >>"$t/rel/latest/download/wakron_linux_amd64.tar.gz"; echo x >>"$t/rel/latest/download/wakron_linux_arm64.tar.gz"
run sh <install.sh >/dev/null 2>&1 && bad "damaged archive accepted"
[ "$sum" = "$(sha256sum "$S/bin/wakron")" ] || bad "damaged archive changed files"; ok "damaged archive refused"
cp dist/* "$t/rel/latest/download/"

run sh -s -- --service <install.sh >/dev/null
u="$t/home dir/.config/systemd/user/wakron.service"
grep -q 'enable -q --now wakron' "$t/calls" || bad "service not enabled"
if command -v systemd-analyze >/dev/null; then systemd-analyze --user verify "$u" 2>&1 | grep -F wakron.service && bad "invalid unit"; fi
echo '# mine' >>"$S/data/config/agents.yaml"; run sh -s -- --service <install.sh >/dev/null
grep -q '# mine' "$S/data/config/agents.yaml" || bad "agents.yaml overwritten"; ok "service, and settings kept on update"
echo 'ExecStart=/other/wakron serve' >"$u"
run sh -s -- --service <install.sh >/dev/null 2>&1 && bad "replaced another service"
grep -q /other/ "$u" || bad "unit overwritten"; ok "another service left alone"

head -c 2500 install.sh >"$t/cut"; rm -r "$S"; run sh <"$t/cut" >/dev/null 2>&1 || true
[ ! -e "$S" ] || bad "a cut-off download ran"; ok "cut-off download does nothing"
