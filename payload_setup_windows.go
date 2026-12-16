//go:build windows && (amd64 || arm64) && setup

package main

import _ "embed"

// The setup carries the console program (ssdwatch.exe) for the Start menu's
// live view; build.sh puts it in payload/ before building.
//
//go:embed payload/ssdwatch.exe
var cliPayload []byte
