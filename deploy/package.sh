#!/bin/sh
# Build the release files into dist/: archives for install.sh, .deb and .apk. Usage: package.sh [VERSION]
set -e
cd "$(dirname "$0")/.."; rm -rf dist; mkdir -p dist
export VERSION="${1:-0.0.0}" ARCH BIN; VERSION=${VERSION#v}
nfpm="go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2"
for ARCH in amd64 arm64; do
  BIN=$(mktemp -d)
  for c in wakron wakron-check wakron-exec; do
    CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -trimpath -ldflags='-s -w' -o "$BIN/$c" "./cmd/$c"
  done
  cp LICENSE "$BIN/"
  tar -czf "dist/wakron_linux_$ARCH.tar.gz" --owner=0 --group=0 -C "$BIN" LICENSE wakron wakron-check wakron-exec
  for p in deb apk; do $nfpm package -f deploy/package/nfpm.yaml -p $p -t "dist/wakron_linux_$ARCH.$p" >/dev/null; done
  rm -r "$BIN"
done
cd dist && sha256sum wakron_linux_* >checksums.txt
