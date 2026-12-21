#!/bin/sh
# Builds single-file executables for every platform into ./dist (needs Go 1.21+).
# VERSION=v1.0.0 ./scripts/build.sh stamps the version shown in Settings > Updates.
set -e
cd "$(dirname "$0")/.."
mkdir -p dist assets
# Bundle the iPXE loaders and wimboot so the finished program works offline from
# its first start. Needs curl and internet access once; files already in
# assets/ipxe are kept. FETCH_IPXE=0 skips this (they are then downloaded at run time).
[ "${FETCH_IPXE:-1}" = 0 ] || sh scripts/fetch-ipxe.sh assets/ipxe
# The WinPE helpers are embedded into bootbeam, so build them first.
#
# They must be built with Go 1.10.8. It is the last Go release that runs on
# Windows Vista / XP based Windows PE, and Vista Setup media boots WinPE 2.0.
# Go 1.11+ needs Windows 7, so a newer helper fails to start in Vista WinPE
# (and Go 1.21+ needs Windows 10). The helper is only stdlib + Win32 calls, so
# the old toolchain builds it fine. Both bitnesses are embedded so 32-bit PE
# works too.
#
# Point GO_OLD at a Go 1.10.8 installation, for example:
#   GO_OLD=/c/Go1108/go/bin/go ./scripts/build.sh
GO_OLD=${GO_OLD:-go1.10.8}
if ! "$GO_OLD" version >/dev/null 2>&1; then
  echo "error: set GO_OLD to a Go 1.10.8 go binary (needed for Vista/XP WinPE)" >&2
  exit 1
fi
echo "building the WinPE helpers (Go 1.10.8: $("$GO_OLD" version))"
for arch in amd64 386; do
  # Go 1.10 predates modules, so build in GOPATH mode; -trimpath arrives only
  # in Go 1.13 and is not used here.
  (cd agent && GO111MODULE=off CGO_ENABLED=0 GOOS=windows GOARCH=$arch \
    "$GO_OLD" build -ldflags "-s -w" -o "../assets/winpeagent-$arch.exe" .)
done
# The Linux live helper is injected into casper live systems by the initrd hook.
# It talks to the X server directly (no cgo, no libs), so it stays a single
# static file and can be built for every Linux architecture here.
echo "building the Linux live helper"
for arch in amd64 arm64; do
  (cd agent/linux && CGO_ENABLED=0 GOOS=linux GOARCH=$arch \
    go build -trimpath -ldflags "-s -w" -o "../../assets/linuxagent-$arch" .)
done
for t in linux/amd64 linux/arm64 linux/arm windows/amd64 windows/arm64 darwin/amd64 darwin/arm64; do
  os=${t%/*}; arch=${t#*/}; ext=""
  [ "$os" = windows ] && ext=".exe"
  echo "building $os/$arch"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=${VERSION:-dev}" -o "dist/bootbeam-$os-$arch$ext" .
done
echo "done: ./dist"
