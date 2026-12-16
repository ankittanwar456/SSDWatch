//go:build darwin

package main

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <stdint.h>
#include <libproc.h>
#include <sys/resource.h>
#include <sys/sysctl.h>
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/IOKitLib.h>

static int ssd_list_pids(int *buf, int cap) {
	return proc_listallpids(buf, cap * (int)sizeof(int));
}

// One cgo call per sample: keeps only readable processes, compacting in place.
static int ssd_sample(int *pids, int n, uint64_t *written, uint64_t *start) {
	int out = 0;
	for (int i = 0; i < n; i++) {
		struct rusage_info_v2 ri;
		if (pids[i] <= 0) continue;
		if (proc_pid_rusage(pids[i], RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) continue;
		pids[out] = pids[i];
		written[out] = ri.ri_diskio_byteswritten;
		start[out] = ri.ri_proc_start_abstime;
		out++;
	}
	return out;
}

static int ssd_start(int pid, uint64_t *start) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) return -1;
	*start = ri.ri_proc_start_abstime;
	return 0;
}

static int ssd_path(int pid, char *buf, int size) {
	return proc_pidpath(pid, buf, (uint32_t)size);
}

static int ssd_procargs(int pid, char *buf, size_t *size) {
	int mib[3] = {CTL_KERN, KERN_PROCARGS2, pid};
	return sysctl(mib, 3, buf, size, NULL, 0);
}

static int ssd_cfstring_is(CFTypeRef v, CFStringRef want) {
	return v != NULL && CFGetTypeID(v) == CFStringGetTypeID() &&
		CFStringCompare((CFStringRef)v, want, 0) == kCFCompareEqualTo;
}

// 1 = internal physical disk, 2 = external physical disk, 0 = skip
// (disk images and virtual devices would double-count writes).
static int ssd_location(io_registry_entry_t e) {
	CFTypeRef pc = IORegistryEntrySearchCFProperty(e, kIOServicePlane, CFSTR("Protocol Characteristics"),
		kCFAllocatorDefault, kIORegistryIterateRecursively | kIORegistryIterateParents);
	if (pc == NULL) return 0;
	int loc = 0;
	if (CFGetTypeID(pc) == CFDictionaryGetTypeID()) {
		CFDictionaryRef d = (CFDictionaryRef)pc;
		CFTypeRef where = CFDictionaryGetValue(d, CFSTR("Physical Interconnect Location"));
		CFTypeRef bus = CFDictionaryGetValue(d, CFSTR("Physical Interconnect"));
		if (ssd_cfstring_is(bus, CFSTR("Secure Digital"))) loc = 2; // SD cards are removable media
		else if (!ssd_cfstring_is(bus, CFSTR("Virtual Interface"))) {
			if (ssd_cfstring_is(where, CFSTR("Internal"))) loc = 1;
			else if (ssd_cfstring_is(where, CFSTR("External"))) loc = 2;
		}
	}
	CFRelease(pc);
	return loc;
}

static int ssd_bytes_written(io_registry_entry_t e, uint64_t *written) {
	CFTypeRef stats = IORegistryEntryCreateCFProperty(e, CFSTR("Statistics"), kCFAllocatorDefault, 0);
	if (stats == NULL) return -1;
	int rc = -1;
	if (CFGetTypeID(stats) == CFDictionaryGetTypeID()) {
		CFTypeRef num = CFDictionaryGetValue((CFDictionaryRef)stats, CFSTR("Bytes (Write)"));
		int64_t v = 0;
		if (num != NULL && CFGetTypeID(num) == CFNumberGetTypeID() &&
			CFNumberGetValue((CFNumberRef)num, kCFNumberSInt64Type, &v) && v >= 0) {
			*written = (uint64_t)v;
			rc = 0;
		}
	}
	CFRelease(stats);
	return rc;
}

typedef struct {
	uint64_t id;
	uint64_t written;
	int external;
} ssd_disk;

static int ssd_disks(ssd_disk *out, int cap, int include_external) {
	io_iterator_t it = 0;
	if (IOServiceGetMatchingServices(0, IOServiceMatching("IOBlockStorageDriver"), &it) != KERN_SUCCESS) return -1;
	int n = 0;
	io_registry_entry_t e;
	while ((e = IOIteratorNext(it)) != 0) {
		int loc = ssd_location(e);
		uint64_t written = 0, id = 0;
		if (n < cap && (loc == 1 || (loc == 2 && include_external)) && ssd_bytes_written(e, &written) == 0 &&
			IORegistryEntryGetRegistryEntryID(e, &id) == KERN_SUCCESS) {
			out[n].id = id;
			out[n].written = written;
			out[n].external = loc == 2;
			n++;
		}
		IOObjectRelease(e);
	}
	IOObjectRelease(it);
	return n;
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const visibilityNote = "Only your own processes are listed. System processes still count in the All disks line."

type sysSource struct {
	pids    []int32
	written []uint64
	start   []uint64
	disk    []C.ssd_disk
	pathBuf []byte
	argBuf  []byte
}

func newSource() (*sysSource, error) {
	return &sysSource{
		pids:    make([]int32, 2048),
		written: make([]uint64, 2048),
		start:   make([]uint64, 2048),
		disk:    make([]C.ssd_disk, 32),
		pathBuf: make([]byte, C.PROC_PIDPATHINFO_MAXSIZE),
	}, nil
}

func (s *sysSource) close() {}

func (s *sysSource) processes(dst []procCounter) ([]procCounter, error) {
	n := 0
	for {
		n = int(C.ssd_list_pids((*C.int)(unsafe.Pointer(&s.pids[0])), C.int(len(s.pids))))
		if n < 0 {
			return dst, errors.New("proc_listallpids failed")
		}
		if n < len(s.pids) {
			break
		}
		size := len(s.pids) * 2
		s.pids = make([]int32, size)
		s.written = make([]uint64, size)
		s.start = make([]uint64, size)
	}
	if n == 0 {
		return dst, nil
	}
	got := int(C.ssd_sample(
		(*C.int)(unsafe.Pointer(&s.pids[0])), C.int(n),
		(*C.uint64_t)(unsafe.Pointer(&s.written[0])),
		(*C.uint64_t)(unsafe.Pointer(&s.start[0]))))
	for i := 0; i < got; i++ {
		dst = append(dst, procCounter{PID: s.pids[i], Start: s.start[i], Written: s.written[i]})
	}
	return dst, nil
}

func (s *sysSource) disks(dst []diskCounter, includeExternal bool) ([]diskCounter, error) {
	ext := C.int(0)
	if includeExternal {
		ext = 1
	}
	n := int(C.ssd_disks(&s.disk[0], C.int(len(s.disk)), ext))
	if n < 0 {
		return dst, errors.New("IOKit disk statistics unavailable")
	}
	for i := 0; i < n; i++ {
		dst = append(dst, diskCounter{
			ID:      strconv.FormatUint(uint64(s.disk[i].id), 16),
			Written: uint64(s.disk[i].written),
		})
	}
	return dst, nil
}

func currentStart(pid int32) (uint64, bool) {
	var start C.uint64_t
	if C.ssd_start(C.int(pid), &start) != 0 {
		return 0, false
	}
	return uint64(start), true
}

func (s *sysSource) identify(pid int32, start uint64) (procIdentity, bool) {
	if got, ok := currentStart(pid); !ok || got != start {
		return procIdentity{}, false
	}
	var path string
	if n := C.ssd_path(C.int(pid), (*C.char)(unsafe.Pointer(&s.pathBuf[0])), C.int(len(s.pathBuf))); n > 0 {
		path = string(s.pathBuf[:n])
	}
	args := s.args(pid)
	id := procIdentity{Path: path}
	key, name, perProcess := groupIdentity(path, args)
	if perProcess {
		key = processScopedKey(key, pid, start)
	}
	id.Key, id.Group = key, name
	if len(args) > 0 {
		id.Cmdline = truncate(strings.Join(strings.Fields(strings.Join(args, " ")), " "), 300)
	}
	return id, true
}

// args reads argv through KERN_PROCARGS2: argc, exec path, NUL padding, argv...
func (s *sysSource) args(pid int32) []string {
	if s.argBuf == nil {
		argmax, err := syscall.SysctlUint32("kern.argmax")
		if err != nil || argmax == 0 {
			argmax = 1 << 20
		}
		s.argBuf = make([]byte, argmax)
	}
	size := C.size_t(len(s.argBuf))
	if C.ssd_procargs(C.int(pid), (*C.char)(unsafe.Pointer(&s.argBuf[0])), &size) != 0 || size < 4 {
		return nil
	}
	buf := s.argBuf[:size]
	argc := int(binary.LittleEndian.Uint32(buf[:4]))
	rest := buf[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return nil
	}
	rest = rest[end:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	args := make([]string, 0, min(argc, 16))
	for i := 0; i < argc && len(rest) > 0 && i < 64; i++ {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			args = append(args, string(rest))
			break
		}
		args = append(args, string(rest[:end]))
		rest = rest[end+1:]
	}
	return args
}

func terminateProcess(pid int32, start uint64) error {
	if got, ok := currentStart(pid); !ok || got != start {
		return errProcessGone
	}
	if err := syscall.Kill(int(pid), syscall.SIGTERM); err != nil {
		return err
	}
	go func() {
		time.Sleep(5 * time.Second)
		if got, ok := currentStart(pid); ok && got == start {
			_ = syscall.Kill(int(pid), syscall.SIGKILL)
		}
	}()
	return nil
}

func acquireSingleInstance(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "ssdwatch.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errAlreadyRunning
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

const dialogScript = `on run argv
	set theTitle to item 1 of argv
	set theSummary to item 2 of argv
	set theMessage to item 3 of argv
	try
		display notification theSummary with title theTitle
	end try
	if (item 4 of argv) is "1" then
		set theButtons to {"Mute 24h", "Remind Me Later", "Quit Processes"}
	else
		set theButtons to {"Mute 24h", "Remind Me Later"}
	end if
	activate
	set r to display dialog theMessage with title theTitle buttons theButtons default button "Remind Me Later" with icon caution giving up after 1800
	if gave up of r then return "gave up"
	return button returned of r
end run`

const notifyScript = `on run argv
	display notification (item 2 of argv) with title (item 1 of argv)
end run`

func prompt(title, summary, message string, canQuit bool) choice {
	quitFlag := "0"
	if canQuit {
		quitFlag = "1"
	}
	out, err := exec.Command("osascript", "-e", dialogScript, title, summary, message, quitFlag).Output()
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

func notify(title, message string) {
	_ = exec.Command("osascript", "-e", notifyScript, title, truncate(message, 240)).Run()
}

// runSetup exists for the Windows setup; macOS installs with `ssdwatch install`.
func runSetup() bool { return false }

func prepareConsole(string, []string) {}

// keepAutostart has nothing to do: launchd restarts the agent itself.
func keepAutostart() {}

// announceInstalled and stopAgent serve the Windows installer.
func announceInstalled() {}

func stopAgent() error {
	return fmt.Errorf("stop is for the Windows installer; use launchctl on macOS")
}

func clearScreen() { os.Stdout.WriteString("\033[H\033[2J") }

const launchLabel = "com.ssdwritewatcher.agent"

func launchAgentPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist"), nil
}

func installAgent() error {
	dir, err := appDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	self, err := executablePath()
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, "ssdwatch")
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run()
	if self != dest {
		if err := copyFile(self, dest, 0o755); err != nil {
			return fmt.Errorf("copy binary: %w", err)
		}
	}
	plistPath, err := launchAgentPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plistPath, []byte(launchPlist(dest)), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	cfgPath, _ := defaultConfigPath()
	if _, _, err := loadConfig(cfgPath); err != nil {
		fmt.Println("warning:", err)
	}
	fmt.Printf("Installed. ssdwatch runs now and at every login.\n  binary: %s\n  config: %s\n", dest, cfgPath)
	return nil
}

func uninstallAgent() error {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run()
	plistPath, err := launchAgentPath()
	if err != nil {
		return err
	}
	if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir, err := appDir()
	if err == nil {
		_ = os.Remove(filepath.Join(dir, "ssdwatch"))
	}
	fmt.Printf("Uninstalled. Your config and event log are still in %s\n", dir)
	return nil
}

func launchPlist(binary string) string {
	var escaped bytes.Buffer
	_ = xmlEscape(&escaped, binary)
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + launchLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + escaped.String() + `</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>ProcessType</key><string>Background</string>
	<key>LowPriorityIO</key><true/>
	<key>Nice</key><integer>10</integer>
</dict>
</plist>
`
}
