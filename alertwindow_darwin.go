//go:build darwin

package main

/*
#cgo LDFLAGS: -framework Cocoa
int ssd_alert_window(const char *json, int len);
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"
)

// AppKit must run on the main thread, and only init can pin main to it.
func init() {
	if len(os.Args) > 1 && os.Args[1] == "alert-window" {
		runtime.LockOSThread()
	}
}

// The window gives up after 30 minutes; this only reaps a stuck process.
const alertWindowDeadline = 31 * time.Minute

var openAlertWindows atomic.Int32

var windowChoices = map[string]choice{
	"remind":  choiceRemind,
	"mute":    choiceMute,
	"quit":    choiceQuit,
	"closed":  choiceDismissed,
	"timeout": choiceDismissed,
}

// prompt shows the warning in a separate process so the watcher itself never
// loads a window: AppKit's memory is only used while a warning is open.
func prompt(a alert, canQuit bool) choice {
	slot := openAlertWindows.Add(1) - 1
	defer openAlertWindows.Add(-1)
	v := newAlertView(a, canQuit)
	v.Slot = int(slot)
	if c, err := showAlertWindow(v); err == nil {
		return c
	}
	return dialogPrompt(a.title(), a.message(), canQuit)
}

func showAlertWindow(v alertView) (choice, error) {
	exe, err := os.Executable()
	if err != nil {
		return choiceDismissed, err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return choiceDismissed, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), alertWindowDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "alert-window")
	cmd.Stdin = bytes.NewReader(data)
	out, runErr := cmd.Output()
	if c, ok := windowChoices[strings.TrimSpace(string(out))]; ok {
		return c, nil
	}
	if ctx.Err() != nil {
		return choiceDismissed, nil
	}
	if runErr == nil {
		runErr = fmt.Errorf("unexpected answer %q", out)
	}
	return choiceDismissed, runErr
}

func runAlertWindow() error {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("alert-window reads its warning from stdin")
	}
	names := []string{"closed", "remind", "mute", "quit", "timeout"}
	r := int(C.ssd_alert_window((*C.char)(unsafe.Pointer(&data[0])), C.int(len(data))))
	if r < 0 || r >= len(names) {
		return errors.New("could not show the warning window")
	}
	fmt.Println(names[r])
	return nil
}

const dialogScript = `on run argv
	if (item 3 of argv) is "1" then
		set theButtons to {"Mute 24h", "Quit Processes", "Remind Me Later"}
	else
		set theButtons to {"Mute 24h", "Remind Me Later"}
	end if
	activate
	set r to display dialog (item 2 of argv) with title (item 1 of argv) buttons theButtons default button "Remind Me Later" cancel button "Remind Me Later" with icon caution giving up after 1800
	if gave up of r then return "gave up"
	return button returned of r
end run`

// dialogPrompt is the fallback when the window process can't start.
func dialogPrompt(title, message string, canQuit bool) choice {
	quitFlag := "0"
	if canQuit {
		quitFlag = "1"
	}
	out, err := exec.Command("osascript", "-e", dialogScript, title, truncate(message, 1500), quitFlag).Output()
	if err != nil {
		return choiceDismissed
	}
	switch strings.TrimSpace(string(out)) {
	case "Quit Processes":
		return choiceQuit
	case "Mute 24h":
		return choiceMute
	case "Remind Me Later":
		return choiceRemind
	}
	return choiceDismissed
}
