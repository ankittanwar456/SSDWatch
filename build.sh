#!/bin/sh
# Builds release binaries into dist/. Run on a Mac: the macOS build needs cgo
# (IOKit), the Windows builds cross-compile without it.
set -eu
cd "$(dirname "$0")"
rm -rf dist
mkdir -p dist/macos

LDFLAGS="-s -w"

CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o dist/macos/ssdwatch-arm64 .
CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 CC="clang -arch x86_64" go build -trimpath -ldflags "$LDFLAGS" -o dist/macos/ssdwatch-amd64 .
lipo -create -output dist/macos/ssdwatch dist/macos/ssdwatch-arm64 dist/macos/ssdwatch-amd64
rm dist/macos/ssdwatch-arm64 dist/macos/ssdwatch-amd64
codesign --force --sign - dist/macos/ssdwatch

# Each Windows setup is the background watcher (ssdwatchw.exe) with the console
# program embedded; opened with no arguments it installs itself.
mkdir -p payload
for arch in amd64 arm64; do
  name=x64
  [ "$arch" = arm64 ] && name=arm64
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$LDFLAGS" -o payload/ssdwatch.exe .
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -tags setup -trimpath -ldflags "$LDFLAGS -H=windowsgui" -o "dist/SSDWriteWatcher-Setup-$name.exe" .
done
rm -rf payload

ls -lh dist/ dist/macos/
