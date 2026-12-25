#!/bin/sh
# Static binaries: they run in any Linux container, musl or glibc.
cd "$(dirname "$0")" && for c in wakebell wakebell-check wakebell-exec; do
  CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/ "./cmd/$c" || exit 1
done
