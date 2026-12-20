#!/bin/sh
# The WinPE helper only builds for Windows, but the code that streams a disk
# to the server has no Windows calls. This runs its tests anywhere by copying
# just those two files into a scratch module.
set -eu
here="$(cd "$(dirname "$0")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cp "$here/agent/capture_stream.go" "$here/agent/capture_stream_test.go" "$tmp/"
printf 'module capturetest\ngo 1.18\n' > "$tmp/go.mod"
cd "$tmp" && go test .
