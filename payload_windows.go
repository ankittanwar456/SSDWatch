//go:build windows && (amd64 || arm64) && !setup

package main

// cliPayload is empty in ordinary builds; build.sh makes the setup with -tags setup.
var cliPayload []byte
