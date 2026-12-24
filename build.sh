#!/bin/sh
# Builds release binaries into dist/. Run on a Mac: the macOS build needs cgo
# (IOKit), the Windows builds cross-compile without it. Elsewhere it builds
# only the Windows files.
set -eu
cd "$(dirname "$0")"
rm -rf dist
mkdir -p dist/macos

LDFLAGS="-s -w"
# Windows builds keep their symbols: antivirus heuristics score stripped Go
# binaries as more suspicious.
WIN_LDFLAGS=""

if [ "$(uname)" = Darwin ]; then
  # Without a target the binary demands the build machine's own macOS version.
  export MACOSX_DEPLOYMENT_TARGET=13.0
  export CGO_CFLAGS="-O2 -mmacosx-version-min=13.0 -Werror=unguarded-availability"
  export CGO_LDFLAGS="-mmacosx-version-min=13.0"
  CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o dist/macos/ssdwatch-arm64 .
  CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 CC="clang -arch x86_64" go build -trimpath -ldflags "$LDFLAGS" -o dist/macos/ssdwatch-amd64 .
  lipo -create -output dist/macos/ssdwatch dist/macos/ssdwatch-arm64 dist/macos/ssdwatch-amd64
  rm dist/macos/ssdwatch-arm64 dist/macos/ssdwatch-amd64
  codesign --force --sign - dist/macos/ssdwatch
fi

# The Windows installer is an MSI holding the windowless program, built with
# wixl (brew install msitools) from installer/SSDWriteWatcher.wxs.
# ssdwatch-cli is the same program built for terminals; it is a separate
# download and is never installed. The .syso adds icon, version info and
# manifest.
#
# Signing needs jsign (brew install jsign) and SIGN_KEYSTORE; see README.
sign() {
  if [ -z "${SIGN_KEYSTORE:-}" ]; then
    echo "not signed: $1 (SIGN_KEYSTORE is not set)" >&2
    return
  fi
  file=$1
  set -- --storetype "${SIGN_STORETYPE:-PKCS12}" --keystore "$SIGN_KEYSTORE"
  [ -n "${SIGN_STOREPASS:-}" ] && set -- "$@" --storepass "$SIGN_STOREPASS"
  [ -n "${SIGN_ALIAS:-}" ] && set -- "$@" --alias "$SIGN_ALIAS"
  [ -n "${SIGN_CERTFILE:-}" ] && set -- "$@" --certfile "$SIGN_CERTFILE"
  jsign "$@" --alg SHA-256 --tsaurl "${SIGN_TSAURL:-http://timestamp.digicert.com}" \
    --name "SSD Write Watcher" --url "https://github.com/ankittanwar456/SSDWatch" "$file"
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
version=$(sed -n 's/^const version = "\(.*\)"/\1/p' main.go)
for arch in amd64 arm64; do
  name=x64
  msiarch=x64
  if [ "$arch" = arm64 ]; then
    # wixl can't make ARM64 packages; a 32-bit one installs the ARM64 program fine.
    name=arm64
    msiarch=x86
  fi
  syso="rsrc_windows_$arch.syso"
  gui="$work/ssdwatchw-$name.exe"
  go run ./tools/winres -arch "$arch" -version "$version" -o "$syso" -ico "$work/app.ico"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$WIN_LDFLAGS -H=windowsgui -X main.guiBuild=yes" -o "$gui" .
  sign "$gui"
  wixl --ext ui -a "$msiarch" -D Version="$version" -D Exe="$gui" -D Icon="$work/app.ico" \
    -o "dist/SSDWriteWatcher-$name.msi" installer/SSDWriteWatcher.wxs
  sign "dist/SSDWriteWatcher-$name.msi"
  go run ./tools/winres -arch "$arch" -version "$version" -file "ssdwatch-cli-$name.exe" -desc "SSD Write Watcher command-line tool" -o "$syso"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "$WIN_LDFLAGS" -o "dist/ssdwatch-cli-$name.exe" .
  sign "dist/ssdwatch-cli-$name.exe"
  rm "$syso"
done

ls -lh dist/ dist/macos/
