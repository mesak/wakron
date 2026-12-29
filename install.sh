#!/bin/sh
# Install or update Wakron on a Linux host. No root needed.
#   curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
#   ... | sh -s -- --service     also run it as a systemd user service
# WAKRON_VERSION=0.1.1 picks a version; the default is the latest release.
set -eu

main() {
  service=no
  for a in "$@"; do
    case $a in
      --service) service=yes ;;
      *) fail "unknown option: $a (only --service)" ;;
    esac
  done
  [ "$(uname -s)" = Linux ] || fail "Wakron runs on Linux only"
  case $(uname -m) in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "no binaries for $(uname -m); build from source instead" ;;
  esac
  for c in curl tar sha256sum; do command -v $c >/dev/null || fail "$c is needed"; done

  releases=${WAKRON_RELEASES_URL:-https://github.com/mesak/wakron/releases}
  if [ -n "${WAKRON_VERSION:-}" ]; then url=$releases/download/v${WAKRON_VERSION#v}
  else url=$releases/latest/download; fi
  home=${XDG_DATA_HOME:-$HOME/.local/share}/wakron
  link=$HOME/.local/bin/wakron
  [ -L "$link" ] || [ ! -e "$link" ] || fail "$link exists and is not a link made by this script"

  mkdir -p "$home/bin" "$(dirname "$link")"
  tmp=$(mktemp -d "$home/.install.XXXXXX"); trap 'rm -rf "$tmp"' EXIT
  f=wakron_linux_$arch.tar.gz
  for n in "$f" checksums.txt; do curl -fsSL "$url/$n" -o "$tmp/$n" || fail "cannot download $url/$n"; done
  (cd "$tmp" && grep "  $f\$" checksums.txt | sha256sum -c - >/dev/null 2>&1) || fail "checksum of $f does not match; nothing was changed"
  mkdir "$tmp/new" && tar -xzf "$tmp/$f" -C "$tmp/new"
  # Rename one by one: running programs and folders mounted in containers stay valid.
  for b in wakron wakron-check wakron-exec; do mv -f "$tmp/new/$b" "$home/bin/$b"; done
  ln -sfn "$home/bin/wakron" "$link"
  echo "Installed in $home/bin"
  case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) echo "Add $HOME/.local/bin to your PATH to run wakron." ;; esac
  command -v docker >/dev/null || echo "Docker was not found. Wakron needs it to wake agents."
  if [ $service = yes ]; then install_service
  elif command -v systemctl >/dev/null && systemctl --user is-active -q wakron 2>/dev/null; then
    echo "Wakron is running. To use the new version: systemctl --user restart wakron"
  fi
}

install_service() {
  command -v systemctl >/dev/null || fail "--service needs systemd"
  unit=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/wakron.service
  if [ -e "$unit" ]; then
    grep -qF "ExecStart=\"$home/bin/wakron\" serve" "$unit" || fail "$unit runs another Wakron; it was left as it is"
    systemctl --user restart wakron
    echo "Service restarted."
    return
  fi
  mkdir -p "$home/data/config" "$(dirname "$unit")"
  [ -e "$home/data/config/agents.yaml" ] || printf 'version: 2\nagents: []\n' >"$home/data/config/agents.yaml"
  cat >"$unit" <<U
[Unit]
Description=Wakron agent scheduler
StartLimitIntervalSec=0

[Service]
Environment="WAKRON_DIR=$home/data"
ExecStart="$home/bin/wakron" serve
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
U
  systemctl --user daemon-reload
  systemctl --user enable -q --now wakron
  echo "Service started. Add your agents to $home/data/config/agents.yaml, then run:"
  echo "  WAKRON_DIR=$home/data wakron config.reload"
  echo "To keep it running after you log out: loginctl enable-linger"
}

fail() { echo "wakron install: $*" >&2; exit 1; }

main "$@" # last line, so a download cut short runs nothing
