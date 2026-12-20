@echo off
rem Rebuilds only the Linux live helper (assets\linuxagent-*) with the Windows Go.
setlocal
pushd "%~dp0.." || exit /b 1
set CGO_ENABLED=0
set GOOS=linux
cd agent\linux || exit /b 1
set GOARCH=amd64
go build -trimpath -ldflags "-s -w" -o ..\..\assets\linuxagent-amd64 . || exit /b 1
echo built assets\linuxagent-amd64
set GOARCH=arm64
go build -trimpath -ldflags "-s -w" -o ..\..\assets\linuxagent-arm64 . || exit /b 1
echo built assets\linuxagent-arm64
popd
endlocal
