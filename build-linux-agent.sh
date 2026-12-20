#!/bin/sh
# Rebuilds only the Linux live helper (assets/linuxagent-*). Same step as in build.sh.
set -e
for arch in amd64 arm64; do
  (cd agent/linux && CGO_ENABLED=0 GOOS=linux GOARCH=$arch \
    go build -trimpath -ldflags "-s -w" -o "../../assets/linuxagent-$arch" .)
  echo "built assets/linuxagent-$arch"
done
