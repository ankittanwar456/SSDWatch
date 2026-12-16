//go:build windows && (amd64 || arm64)

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// The installer (installer/SSDWriteWatcher.wxs) copies the program, writes the
// sign-in entry and the Start menu shortcuts; the program only keeps them right.
const (
	productName      = "SSD Write Watcher"
	upgradeCode      = "{8C836E56-7B06-4814-974C-FE64FC4AEECB}" // the installer's UpgradeCode
	runKeyPath       = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValueName     = appDirName
	oldUninstallKey  = `Software\Microsoft\Windows\CurrentVersion\Uninstall\` + appDirName
	hkeyCurrentUser  = 0x80000001
	keySetValue      = 0x0002
	regSZ            = 1
	detachedProcess  = 0x00000008
	errorNoMoreItems = 259
)

var (
	procRegDeleteKeyW    = advapi32.NewProc("RegDeleteKeyW")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")

	msi                         = systemDLL("msi.dll")
	procMsiEnumRelatedProductsW = msi.NewProc("MsiEnumRelatedProductsW")
)

func installDir() (string, error) {
	base, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appDirName), nil
}

// withKey opens an HKCU key for writing, creating it when create is set.
func withKey(path string, create bool, fn func(key syscall.Handle) error) error {
	p, _ := syscall.UTF16PtrFromString(path)
	var key syscall.Handle
	var rc uintptr
	if create {
		rc, _, _ = procRegCreateKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(p)), 0, 0, 0, keySetValue, 0, uintptr(unsafe.Pointer(&key)), 0)
	} else {
		rc, _, _ = procRegOpenKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(p)), 0, keySetValue, uintptr(unsafe.Pointer(&key)))
		if syscall.Errno(rc) == syscall.ERROR_FILE_NOT_FOUND {
			return nil
		}
	}
	if rc != 0 {
		return fmt.Errorf("open %s: %v", path, syscall.Errno(rc))
	}
	defer procRegCloseKey.Call(uintptr(key))
	return fn(key)
}

func regSetString(path, name, value string) error {
	u := utf16.Encode([]rune(value + "\x00"))
	return withKey(path, true, func(key syscall.Handle) error {
		n, _ := syscall.UTF16PtrFromString(name)
		rc, _, _ := procRegSetValueExW.Call(uintptr(key), uintptr(unsafe.Pointer(n)), 0, regSZ,
			uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)*2))
		if rc != 0 {
			return fmt.Errorf("set %s: %v", name, syscall.Errno(rc))
		}
		return nil
	})
}

func regDeleteKey(path string) {
	p, _ := syscall.UTF16PtrFromString(path)
	procRegDeleteKeyW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(p)))
}

func runCommand(gui string) string { return `"` + gui + `" run` }

func readRunValue() string {
	path, _ := syscall.UTF16PtrFromString(runKeyPath)
	var key syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, path, 0, syscall.KEY_QUERY_VALUE, &key) != nil {
		return ""
	}
	defer syscall.RegCloseKey(key)
	name, _ := syscall.UTF16PtrFromString(runValueName)
	buf := make([]uint16, 1024)
	size := uint32(len(buf) * 2)
	var typ uint32
	if syscall.RegQueryValueEx(key, name, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &size) != nil || typ != regSZ {
		return ""
	}
	return syscall.UTF16ToString(buf[:size/2])
}

// keepAutostart restores the sign-in entry if something deleted or changed it,
// writing only when it is wrong. Only the installed copy does this. Turning it
// off in Task Manager's Startup tab is a separate setting and stays respected.
func keepAutostart() {
	self, err := executablePath()
	if err != nil {
		return
	}
	dir, err := installDir()
	if err != nil || !strings.EqualFold(self, filepath.Join(dir, "ssdwatchw.exe")) {
		return
	}
	// The 1.0.x setups registered with Settings > Apps themselves and shipped a
	// separate console program; the installer now does the registering.
	regDeleteKey(oldUninstallKey)
	os.Remove(filepath.Join(dir, "ssdwatch.exe"))

	if want := runCommand(self); !strings.EqualFold(readRunValue(), want) {
		_ = regSetString(runKeyPath, runValueName, want)
	}
}

func hasConsole() bool {
	h, _, _ := procGetConsoleWindow.Call()
	return h != 0
}

func startWatcher(gui string) error {
	cmd := exec.Command(gui, "run")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// guiBuild is set by build.sh for the windowless program; only that one is
// installed, or a console window would open at every sign-in.
var guiBuild string

func installAgent() error {
	return fmt.Errorf("install with the SSDWriteWatcher .msi file instead")
}

// runSetup is what the program does when opened from Explorer with no
// arguments: as the installed copy, make sure it runs.
func runSetup() bool {
	if hasConsole() {
		return false // started from a terminal: show the usage instead
	}
	self, err := executablePath()
	if err != nil {
		messageBox(productName, err.Error(), mbOK|mbIconWarning)
		return true
	}
	dir, _ := installDir()
	if !strings.EqualFold(self, filepath.Join(dir, "ssdwatchw.exe")) {
		messageBox(productName, "To install "+productName+", open the SSDWriteWatcher .msi file.", mbOK|mbIconInformation)
		return true
	}
	_ = startWatcher(self)
	messageBox(productName, productName+" is installed and watching your drives. It starts by itself every time you sign in.\n\n"+
		"Open "+productName+" from the Start menu to see what is writing to disk or to change the limits.", mbOK|mbIconInformation)
	return true
}

// stopAgent is what the installer runs before it replaces or removes the
// program: it ends every other process running from the install folder.
func stopAgent() error {
	dir, err := installDir()
	if err != nil {
		return err
	}
	src, err := newSource()
	if err != nil {
		return err
	}
	defer src.close()
	procs, err := src.processes(nil)
	if err != nil {
		return err
	}
	self := int32(os.Getpid())
	var stuck []string
	for _, p := range procs {
		if p.PID == self {
			continue
		}
		h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(p.PID))
		if err != nil {
			continue
		}
		path := src.imagePath(h)
		syscall.CloseHandle(h)
		if path == "" || !strings.EqualFold(filepath.Dir(path), dir) {
			continue
		}
		if !stopProcess(p) {
			stuck = append(stuck, fmt.Sprintf("%s (pid %d)", filepath.Base(path), p.PID))
		}
	}
	if len(stuck) > 0 {
		return fmt.Errorf("could not close %s", strings.Join(stuck, ", "))
	}
	return nil
}

func stopProcess(p procCounter) bool {
	h, err := syscall.OpenProcess(processTerminate|processQueryLimitedInformation|syscall.SYNCHRONIZE, false, uint32(p.PID))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	if !sameProcess(h, p.Start) {
		return true // already gone, and the PID now belongs to someone else
	}
	if err := syscall.TerminateProcess(h, 1); err != nil {
		return false
	}
	event, err := syscall.WaitForSingleObject(h, 5000)
	return err == nil && event == syscall.WAIT_OBJECT_0
}

// uninstallAgent hands over to Windows Installer, as Settings > Apps does.
func uninstallAgent() error {
	code, err := installedProductCode()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(systemDirectory(), "msiexec.exe"), "/x", code)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("uninstall: %w", err)
	}
	return nil
}

func installedProductCode() (string, error) {
	upgrade, _ := syscall.UTF16PtrFromString(upgradeCode)
	var buf [39]uint16 // a GUID in braces, and the terminator
	rc, _, _ := procMsiEnumRelatedProductsW.Call(uintptr(unsafe.Pointer(upgrade)), 0, 0, uintptr(unsafe.Pointer(&buf[0])))
	switch rc {
	case 0:
		return syscall.UTF16ToString(buf[:]), nil
	case errorNoMoreItems:
		return "", fmt.Errorf("%s is not installed", productName)
	default:
		return "", fmt.Errorf("look up the installed version: %v", syscall.Errno(rc))
	}
}

var (
	procAllocConsole  = kernel32.NewProc("AllocConsole")
	procAttachConsole = kernel32.NewProc("AttachConsole")
)

const attachParentProcess = ^uintptr(0) // (DWORD)-1

// prepareConsole gives the windowless program somewhere to print: the live
// view opens its own console window, and other text commands print to the
// terminal they were started from, if any. Output already redirected to a
// file or pipe is left where it goes.
func prepareConsole(cmd string, args []string) {
	if hasConsole() {
		return
	}
	needOut, needErr, needIn := !stdHandleSet(syscall.STD_OUTPUT_HANDLE), !stdHandleSet(syscall.STD_ERROR_HANDLE), !stdHandleSet(syscall.STD_INPUT_HANDLE)
	switch {
	case cmd == "run" && isDryRun(args):
		// Attach even when output is redirected, so Ctrl+C in that terminal stops it.
		if ok, _, _ := procAttachConsole.Call(attachParentProcess); ok == 0 {
			return
		}
	case cmd == "run" || cmd == "uninstall" || cmd == "test-alert":
		return // the background watcher and the dialogs need no console
	case !needOut && !needErr:
		return
	case cmd == "top":
		if ok, _, _ := procAllocConsole.Call(); ok == 0 {
			return
		}
	default:
		if ok, _, _ := procAttachConsole.Call(attachParentProcess); ok == 0 {
			return
		}
	}
	if needOut || needErr {
		if out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
			if needOut {
				os.Stdout = out
			}
			if needErr {
				os.Stderr = out
			}
		}
	}
	if needIn {
		if in, err := os.OpenFile("CONIN$", os.O_RDWR, 0); err == nil {
			os.Stdin = in
		}
	}
}

func isDryRun(args []string) bool {
	opts, err := parseRunFlags(args, io.Discard)
	return err == nil && opts.dryRun
}

// stdHandleSet reports whether the process was started with this standard
// handle pointing somewhere, such as a file it was redirected to.
func stdHandleSet(which int) bool {
	h, err := syscall.GetStdHandle(which)
	return err == nil && h != 0 && h != syscall.InvalidHandle
}
