//go:build windows && (amd64 || arm64)

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	productName      = "SSD Write Watcher"
	runKeyPath       = `Software\Microsoft\Windows\CurrentVersion\Run`
	approvedKeyPath  = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
	uninstallKeyPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall\` + appDirName
	runValueName     = appDirName
	hkeyCurrentUser  = 0x80000001
	keySetValue      = 0x0002
	regSZ            = 1
	regDWORD         = 4
	detachedProcess  = 0x00000008
	mbYesNo          = 0x4
	mbIconQuestion   = 0x20
)

var (
	procRegDeleteKeyW    = advapi32.NewProc("RegDeleteKeyW")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")
)

func installDir() (string, error) {
	base, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appDirName), nil
}

func startMenuDir() (string, error) {
	roaming, err := os.UserConfigDir() // %APPDATA%
	if err != nil {
		return "", err
	}
	return filepath.Join(roaming, `Microsoft\Windows\Start Menu\Programs`, productName), nil
}

// withKey opens an HKCU key for writing, creating it when create is set.
// Without create, a missing key means there is nothing to change.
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

func regSet(path, name string, typ uint32, data []byte) error {
	return withKey(path, true, func(key syscall.Handle) error {
		n, _ := syscall.UTF16PtrFromString(name)
		rc, _, _ := procRegSetValueExW.Call(uintptr(key), uintptr(unsafe.Pointer(n)), 0, uintptr(typ),
			uintptr(unsafe.Pointer(unsafe.SliceData(data))), uintptr(len(data)))
		if rc != 0 {
			return fmt.Errorf("set %s: %v", name, syscall.Errno(rc))
		}
		return nil
	})
}

func regSetString(path, name, value string) error {
	u := utf16.Encode([]rune(value + "\x00"))
	return regSet(path, name, regSZ, unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), len(u)*2))
}

func regSetDWORD(path, name string, value uint32) error {
	return regSet(path, name, regDWORD, binary.LittleEndian.AppendUint32(nil, value))
}

func regDeleteValue(path, name string) error {
	return withKey(path, false, func(key syscall.Handle) error {
		n, _ := syscall.UTF16PtrFromString(name)
		rc, _, _ := procRegDeleteValueW.Call(uintptr(key), uintptr(unsafe.Pointer(n)))
		if rc != 0 && syscall.Errno(rc) != syscall.ERROR_FILE_NOT_FOUND {
			return fmt.Errorf("delete %s: %v", name, syscall.Errno(rc))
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
	if want := runCommand(self); readRunValue() != want {
		_ = regSetString(runKeyPath, runValueName, want)
	}
}

// stopInstalled ends every process running from the install folder except
// this one (the watcher, an open live view), so its files can be replaced or
// deleted, and waits for each to exit.
func stopInstalled(dir string) error {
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
		return fmt.Errorf("could not close %s; close it and try again", strings.Join(stuck, ", "))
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

func startWatcher(gui string) error {
	cmd := exec.Command(gui, "run")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// resumeWatching restarts whatever watcher is installed after a failed
// install or uninstall stopped it, so protection isn't left off.
func resumeWatching(dir string) {
	if gui := filepath.Join(dir, "ssdwatchw.exe"); fileExists(gui) {
		_ = startWatcher(gui)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func hasConsole() bool {
	h, _, _ := procGetConsoleWindow.Call()
	return h != 0
}

// placeFile writes through a temp file, then retries the rename for a few
// seconds because a just-killed watcher can hold its file briefly.
func placeFile(dst string, data []byte) error {
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return err
	}
	var err error
	for range 20 {
		if err = os.Rename(tmp, dst); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	os.Remove(tmp)
	return err
}

// install puts the program in place, registers it to start at sign-in and
// with Settings > Apps, adds Start menu shortcuts, and starts it.
func install(src string, data []byte) (string, error) {
	dir, err := installDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := stopInstalled(dir); err != nil {
		resumeWatching(dir)
		return "", err
	}
	gui := filepath.Join(dir, "ssdwatchw.exe")
	if !strings.EqualFold(src, gui) {
		if err := placeFile(gui, data); err != nil {
			resumeWatching(dir)
			return "", fmt.Errorf("copy ssdwatchw.exe: %w", err)
		}
	}
	os.Remove(filepath.Join(dir, "ssdwatch.exe")) // separate console program of 1.0.0 and 1.0.1
	removeUninstallLeftovers(dir)
	if err := regSetString(runKeyPath, runValueName, runCommand(gui)); err != nil {
		resumeWatching(dir)
		return "", err
	}
	registerUninstall(dir, uint32(len(data)/1024))
	cfgPath, _ := defaultConfigPath()
	_, _, _ = loadConfig(cfgPath) // creates the defaults the Settings shortcut opens
	_ = createShortcuts(gui)
	if err := startWatcher(gui); err != nil {
		return "", fmt.Errorf("start watcher: %w", err)
	}
	return dir, nil
}

func registerUninstall(dir string, sizeKB uint32) {
	gui := filepath.Join(dir, "ssdwatchw.exe")
	for _, v := range [][2]string{
		{"DisplayName", productName},
		{"DisplayVersion", version},
		{"Publisher", productName},
		{"DisplayIcon", gui},
		{"InstallLocation", dir},
		{"UninstallString", `"` + gui + `" uninstall`},
	} {
		_ = regSetString(uninstallKeyPath, v[0], v[1])
	}
	_ = regSetDWORD(uninstallKeyPath, "NoModify", 1)
	_ = regSetDWORD(uninstallKeyPath, "NoRepair", 1)
	_ = regSetDWORD(uninstallKeyPath, "EstimatedSize", sizeKB)
}

var (
	ole32                = systemDLL("ole32.dll")
	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")

	clsidShellLink = guid{0x00021401, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLinkW  = guid{0x000214F9, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidPersistFile = guid{0x0000010B, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

const (
	coinitApartmentThreaded = 0x2
	clsctxInprocServer      = 0x1
	rpcEChangedMode         = 0x80010106

	// Vtable slots, counting IUnknown's QueryInterface, AddRef, Release as 0-2.
	vtQueryInterface = 0
	vtRelease        = 2
	vtSetArguments   = 11 // IShellLinkW
	vtSetPath        = 20 // IShellLinkW
	vtSave           = 6  // IPersistFile
)

// comMethod returns slot index of a COM object's vtable.
func comMethod(obj unsafe.Pointer, index uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(vtbl, index*unsafe.Sizeof(uintptr(0))))
}

func failed(hr uintptr) bool { return int32(hr) < 0 }

func createShortcuts(gui string) error {
	menu, err := startMenuDir()
	if err != nil {
		return err
	}
	cfgPath, err := defaultConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(menu, 0o755); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if failed(hr) && hr != rpcEChangedMode {
		return fmt.Errorf("CoInitializeEx: 0x%x", hr)
	}
	if !failed(hr) {
		defer procCoUninitialize.Call()
	}
	notepad := filepath.Join(filepath.Dir(systemDirectory()), "notepad.exe")
	for _, s := range shortcuts(gui, notepad, cfgPath) {
		if err := saveShortcut(filepath.Join(menu, s[0]+".lnk"), s[1], s[2]); err != nil {
			return err
		}
	}
	return nil
}

func shortcuts(gui, notepad, cfgPath string) [][3]string {
	return [][3]string{
		{"What is writing to disk", gui, "top"},
		{"Settings", notepad, `"` + cfgPath + `"`},
		{"Warning history", notepad, `"` + filepath.Join(filepath.Dir(cfgPath), "events.log") + `"`},
	}
}

func saveShortcut(lnk, target, args string) error {
	var link unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidShellLinkW)), uintptr(unsafe.Pointer(&link)))
	if failed(hr) || link == nil {
		return fmt.Errorf("create shell link: 0x%x", hr)
	}
	defer syscall.SyscallN(comMethod(link, vtRelease), uintptr(link))

	t, _ := syscall.UTF16PtrFromString(target)
	if hr, _, _ := syscall.SyscallN(comMethod(link, vtSetPath), uintptr(link), uintptr(unsafe.Pointer(t))); failed(hr) {
		return fmt.Errorf("set shortcut target: 0x%x", hr)
	}
	a, _ := syscall.UTF16PtrFromString(args)
	if hr, _, _ := syscall.SyscallN(comMethod(link, vtSetArguments), uintptr(link), uintptr(unsafe.Pointer(a))); failed(hr) {
		return fmt.Errorf("set shortcut arguments: 0x%x", hr)
	}
	var file unsafe.Pointer
	hr, _, _ = syscall.SyscallN(comMethod(link, vtQueryInterface), uintptr(link),
		uintptr(unsafe.Pointer(&iidPersistFile)), uintptr(unsafe.Pointer(&file)))
	if failed(hr) || file == nil {
		return fmt.Errorf("query IPersistFile: 0x%x", hr)
	}
	defer syscall.SyscallN(comMethod(file, vtRelease), uintptr(file))
	p, _ := syscall.UTF16PtrFromString(lnk)
	if hr, _, _ := syscall.SyscallN(comMethod(file, vtSave), uintptr(file), uintptr(unsafe.Pointer(p)), 1); failed(hr) {
		return fmt.Errorf("save shortcut: 0x%x", hr)
	}
	return nil
}

// guiBuild is set by build.sh for the windowless program; only that one may
// be installed, or a console window would open at every sign-in.
var guiBuild string

// installAgent is `ssdwatchw.exe install`: a setup without the dialogs.
func installAgent() error {
	if guiBuild != "yes" {
		return fmt.Errorf("this is the command-line tool; install with SSDWriteWatcher-Setup instead")
	}
	self, err := executablePath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if _, err := install(self, data); err != nil {
		return err
	}
	cfgPath, _ := defaultConfigPath()
	fmt.Printf("Installed. ssdwatch runs now and at every sign-in.\n  config: %s\n", cfgPath)
	return nil
}

// runSetup is what the program does when opened from Explorer with no
// arguments: install itself, or, as the installed copy, make sure it runs.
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
	if strings.EqualFold(self, filepath.Join(dir, "ssdwatchw.exe")) {
		_ = startWatcher(self)
		messageBox(productName, productName+" is installed and watching your drives. It starts by itself every time you sign in.\n\n"+
			"Open "+productName+" from the Start menu to see what is writing to disk or to change the limits.", mbOK|mbIconInformation)
		return true
	}
	ask := productName + " warns you when an app writes a dangerous amount of data to your SSD, so a runaway program can be stopped before it wears the drive out.\n\n" +
		"It installs for your account only, needs no admin rights, runs quietly in the background and starts by itself every time you sign in.\n\nInstall it now?"
	if messageBox(productName+" Setup", ask, mbOKCancel|mbIconInformation) != idOK {
		return true
	}
	data, err := os.ReadFile(self)
	if err == nil {
		_, err = install(self, data)
	}
	if err != nil {
		messageBox(productName+" Setup", "Setup could not finish: "+err.Error(), mbOK|mbIconWarning)
		return true
	}
	messageBox(productName+" Setup", productName+" is installed and watching your drives. It starts by itself every time you sign in.\n\n"+
		"Start menu > "+productName+": see what is writing to disk, change the limits, or read past warnings.\n"+
		"To remove it: Settings > Apps > "+productName+".", mbOK|mbIconInformation)
	return true
}

func uninstallAgent() error {
	// Not !hasConsole(): a console started without a window (CI, services) has none.
	gui := guiBuild == "yes"
	if gui && messageBox(productName, "Uninstall "+productName+"?\n\nIt will stop watching your drives and will no longer start when you sign in.",
		mbOKCancel|mbIconWarning|mbDefButton2) != idOK {
		return nil
	}
	err := uninstall(gui)
	if err != nil && gui {
		messageBox(productName, "Uninstall could not finish: "+err.Error(), mbOK|mbIconWarning)
	}
	return err
}

func uninstall(gui bool) error {
	dir, err := installDir()
	if err != nil {
		return err
	}
	// Stop first: the running watcher would put the sign-in entry back.
	if err := stopInstalled(dir); err != nil {
		resumeWatching(dir)
		return err
	}
	if err := regDeleteValue(runKeyPath, runValueName); err != nil {
		resumeWatching(dir)
		return err
	}
	_ = regDeleteValue(approvedKeyPath, runValueName)
	regDeleteKey(uninstallKeyPath)
	if menu, err := startMenuDir(); err == nil {
		for _, s := range shortcuts("", "", "") {
			os.Remove(filepath.Join(menu, s[0]+".lnk"))
		}
		os.Remove(menu)
	}

	self, _ := executablePath()
	var left []string
	for _, name := range []string{"ssdwatchw.exe", "ssdwatch.exe"} {
		path := filepath.Join(dir, name)
		os.Remove(path + ".new")
		gone := false
		if strings.EqualFold(path, self) {
			gone = moveAside(path)
		} else {
			gone = removeSoon(path)
		}
		if !gone {
			left = append(left, path)
		}
	}
	os.Remove(dir)

	cfgDir, _ := appDir()
	message := productName + " is uninstalled."
	if gui && messageBox(productName, "Also delete your settings and warning history?", mbYesNo|mbIconQuestion|mbDefButton2) == idYes {
		for _, name := range []string{"config.json", "config.json.tmp", "events.log", "events.log.1"} {
			os.Remove(filepath.Join(cfgDir, name))
		}
		os.Remove(cfgDir)
	} else {
		message += "\nYour settings and warning history are still in " + cfgDir
	}
	if len(left) > 0 {
		message += "\n\nWindows would not let these be removed; you can delete them yourself:\n" + strings.Join(left, "\n")
	}
	if gui {
		messageBox(productName, message, mbOK|mbIconInformation)
	} else {
		fmt.Println(message)
	}
	return nil
}

func removeSoon(path string) bool {
	for range 20 {
		if err := os.Remove(path); err == nil || os.IsNotExist(err) {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

const leftoverPattern = "SSDWriteWatcher-removed-*.exe"

// leftoverDirs are where a running uninstaller can be moved: the temp folder,
// which Windows cleans up, else the install folder's parent, which is always
// on the same drive (a move can't cross drives).
func leftoverDirs(installDir string) []string {
	return []string{os.TempDir(), filepath.Dir(installDir)}
}

// moveAside moves the running uninstaller out of the install folder. Windows
// won't delete a running program, but it can move one; the next install
// removes it.
func moveAside(path string) bool {
	for _, dir := range leftoverDirs(filepath.Dir(path)) {
		f, err := os.CreateTemp(dir, leftoverPattern)
		if err != nil {
			continue
		}
		f.Close()
		if os.Rename(path, f.Name()) == nil {
			return true
		}
		os.Remove(f.Name())
	}
	return false
}

func removeUninstallLeftovers(installDir string) {
	for _, dir := range leftoverDirs(installDir) {
		matches, _ := filepath.Glob(filepath.Join(dir, leftoverPattern))
		for _, m := range matches {
			os.Remove(m) // one still running stays until next time
		}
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
