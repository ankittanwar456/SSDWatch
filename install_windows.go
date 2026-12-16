//go:build windows && (amd64 || arm64)

package main

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	createNoWindow   = 0x08000000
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

func hiddenCommand(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	return cmd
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

type installFile struct {
	name string // in the install folder
	src  string // where data came from; a file is not rewritten onto itself
	data []byte
}

// install puts the watcher in place, registers it to start at sign-in and
// with Settings > Apps, adds Start menu shortcuts, and starts it.
func install(files []installFile) (string, error) {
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
	size := 0
	for _, f := range files {
		size += len(f.data)
		dst := filepath.Join(dir, f.name)
		if strings.EqualFold(f.src, dst) {
			continue
		}
		if err := placeFile(dst, f.data); err != nil {
			resumeWatching(dir)
			return "", fmt.Errorf("copy %s: %w", f.name, err)
		}
	}
	gui := filepath.Join(dir, "ssdwatchw.exe")
	if err := regSetString(runKeyPath, runValueName, runCommand(gui)); err != nil {
		resumeWatching(dir)
		return "", err
	}
	registerUninstall(dir, uint32(size/1024))
	cfgPath, _ := defaultConfigPath()
	_, _, _ = loadConfig(cfgPath) // creates the defaults the Settings shortcut opens
	_ = createShortcuts(dir)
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

// createShortcuts asks PowerShell's WScript.Shell to write the .lnk files,
// which saves implementing the IShellLink COM interface here.
func createShortcuts(dir string) error {
	menu, err := startMenuDir()
	if err != nil {
		return err
	}
	cfgPath, err := defaultConfigPath()
	if err != nil {
		return err
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	notepad := filepath.Join(filepath.Dir(systemDirectory()), "notepad.exe")
	var script strings.Builder
	fmt.Fprintf(&script, "$ErrorActionPreference='Stop';$w=New-Object -ComObject WScript.Shell;New-Item -ItemType Directory -Force -Path %s|Out-Null;", quote(menu))
	for _, s := range [][3]string{
		{"What is writing to disk", filepath.Join(dir, "ssdwatch.exe"), "top"},
		{"Settings", notepad, `"` + cfgPath + `"`},
		{"Warning history", notepad, `"` + filepath.Join(filepath.Dir(cfgPath), "events.log") + `"`},
	} {
		fmt.Fprintf(&script, "$s=$w.CreateShortcut(%s);$s.TargetPath=%s;$s.Arguments=%s;$s.Save();",
			quote(filepath.Join(menu, s[0]+".lnk")), quote(s[1]), quote(s[2]))
	}
	u := utf16.Encode([]rune(script.String()))
	encoded := base64.StdEncoding.EncodeToString(unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), len(u)*2))
	ps := filepath.Join(systemDirectory(), `WindowsPowerShell\v1.0\powershell.exe`)
	cmd := hiddenCommand(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		_ = cmd.Process.Kill()
		return fmt.Errorf("creating shortcuts timed out")
	}
}

// installAgent is the console `ssdwatch install`: it installs the
// ssdwatchw.exe found next to it.
func installAgent() error {
	self, err := executablePath()
	if err != nil {
		return err
	}
	guiSrc := filepath.Join(filepath.Dir(self), "ssdwatchw.exe")
	gui, err := os.ReadFile(guiSrc)
	if err != nil {
		return fmt.Errorf("ssdwatchw.exe must be next to %s; or run SSDWriteWatcher-Setup instead", self)
	}
	cli, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if _, err := install([]installFile{{"ssdwatchw.exe", guiSrc, gui}, {"ssdwatch.exe", self, cli}}); err != nil {
		return err
	}
	cfgPath, _ := defaultConfigPath()
	fmt.Printf("Installed. ssdwatch runs now and at every sign-in.\n  config: %s\n", cfgPath)
	return nil
}

// runSetup is what the setup does when it is opened from Explorer. Only a
// setup build carries the console program; any other build returns false.
func runSetup() bool {
	if len(cliPayload) == 0 {
		return false
	}
	self, err := executablePath()
	if err != nil {
		messageBox(productName, err.Error(), mbOK|mbIconWarning)
		return true
	}
	dir, _ := installDir()
	if strings.EqualFold(self, filepath.Join(dir, "ssdwatchw.exe")) {
		// The installed copy was opened by hand: make sure it's watching.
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
	gui, err := os.ReadFile(self)
	if err == nil {
		_, err = install([]installFile{{"ssdwatchw.exe", self, gui}, {"ssdwatch.exe", "", cliPayload}})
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
	gui := !hasConsole()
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
		for _, name := range []string{"What is writing to disk", "Settings", "Warning history"} {
			os.Remove(filepath.Join(menu, name+".lnk"))
		}
		os.Remove(menu)
	}

	self, _ := executablePath()
	var later []string
	for _, name := range []string{"ssdwatchw.exe", "ssdwatch.exe"} {
		path := filepath.Join(dir, name)
		os.Remove(path + ".new")
		if strings.EqualFold(path, self) || !removeSoon(path) {
			later = append(later, path)
		}
	}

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
	if gui {
		messageBox(productName, message, mbOK|mbIconInformation)
	} else {
		fmt.Println(message)
	}
	if len(later) > 0 {
		deleteAfterExit(later, dir)
	} else {
		os.Remove(dir)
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

// deleteAfterExit removes files Windows won't delete while this process runs
// (its own executable), from a hidden cmd.exe that waits for it to exit.
func deleteAfterExit(files []string, dir string) {
	cmdExe := filepath.Join(systemDirectory(), "cmd.exe")
	var line strings.Builder
	fmt.Fprintf(&line, `"%s" /d /s /c "ping -n 4 127.0.0.1 >nul`, cmdExe)
	for _, f := range files {
		fmt.Fprintf(&line, ` & del /f /q "%s"`, f)
	}
	fmt.Fprintf(&line, ` & rmdir "%s""`, dir)
	cmd := exec.Command(cmdExe)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line.String(), CreationFlags: createNoWindow}
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}
