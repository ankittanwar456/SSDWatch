//go:build windows && (amd64 || arm64)

package main

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

var (
	shell32              = systemDLL("shell32.dll")
	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procPeekMessageW     = user32.NewProc("PeekMessageW")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procLoadIconW        = user32.NewProc("LoadIconW")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
)

const (
	nimAdd       = 0
	nimDelete    = 2
	nifIcon      = 0x2
	nifTip       = 0x4
	nifInfo      = 0x10
	niifUser     = 0x4
	niifLarge    = 0x20
	pmRemove     = 0x1
	appIconID    = 1 // the icon group tools/winres writes
	toastShownMs = 30_000
)

// notifyIconData is NOTIFYICONDATAW.
type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	TimeoutVersion  uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        [16]byte
	BalloonIcon     uintptr
}

// announceInstalled shows a Windows notification that the installer has set
// the watcher up. It is a tray balloon, which Windows shows as a toast, so it
// needs no app registration; the icon is removed again after a while.
func announceInstalled() {
	goSafe(func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		class, _ := syscall.UTF16PtrFromString("STATIC")
		wnd, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		if wnd == 0 {
			return
		}
		defer procDestroyWindow.Call(wnd)
		module, _, _ := procGetModuleHandleW.Call(0)
		icon, _, _ := procLoadIconW.Call(module, appIconID)

		nid := notifyIconData{Wnd: wnd, ID: 1, Flags: nifIcon | nifTip | nifInfo, Icon: icon, BalloonIcon: icon, InfoFlags: niifUser | niifLarge}
		nid.Size = uint32(unsafe.Sizeof(nid))
		copy(nid.Tip[:len(nid.Tip)-1], syscall.StringToUTF16(productName))
		copy(nid.InfoTitle[:len(nid.InfoTitle)-1], syscall.StringToUTF16(productName+" is installed"))
		copy(nid.Info[:len(nid.Info)-1], syscall.StringToUTF16(
			"It's running in the background and starts by itself when you sign in. Open it from the Start menu to see what is writing to your SSD."))
		if ok, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid))); ok == 0 {
			return
		}
		defer procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		pumpMessages(toastShownMs * time.Millisecond)
	})
}

// pumpMessages keeps the window's thread answering messages, such as the
// shell's, until d has passed.
func pumpMessages(d time.Duration) {
	var msg [48]byte // MSG
	for end := time.Now().Add(d); time.Now().Before(end); {
		for {
			got, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0, pmRemove)
			if got == 0 {
				break
			}
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg[0])))
		}
		time.Sleep(100 * time.Millisecond)
	}
}
