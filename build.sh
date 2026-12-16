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

# The Windows setup is the windowless program itself: opened from Explorer it
# installs itself. ssdwatch-cli is the same program built for terminals; it is
# a separate download and is never installed. The .syso adds icon, version
# info and manifest.
version=$(sed -n 's/^const version = "\(.*\)"/\1/p' main.go)
for arch in amd64 arm64; do
  name=x64
  [ "$arch" = arm64 ] && name=arm64
  syso="rsrc_windows_$arch.syso"
  go run ./tools/winres -arch "$arch" -version "$version" -o "$syso"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$LDFLAGS -H=windowsgui -X main.guiBuild=yes" -o "dist/SSDWriteWatcher-Setup-$name.exe" .
  go run ./tools/winres -arch "$arch" -version "$version" -file "ssdwatch-cli-$name.exe" -desc "SSD Write Watcher command-line tool" -o "$syso"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$LDFLAGS" -o "dist/ssdwatch-cli-$name.exe" .
  rm "$syso"
done

ls -lh dist/ dist/macos/
