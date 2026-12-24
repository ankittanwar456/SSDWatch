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
#include <mach/mach.h>

// The host port is kept: each mach_host_self() call adds a port reference.
static mach_port_t ssd_host;

static int ssd_swapouts(uint64_t *bytes) {
	if (ssd_host == MACH_PORT_NULL) ssd_host = mach_host_self();
	vm_statistics64_data_t vm;
	mach_msg_type_number_t n = HOST_VM_INFO64_COUNT;
	if (host_statistics64(ssd_host, HOST_VM_INFO64, (host_info64_t)&vm, &n) != KERN_SUCCESS) return -1;
	*bytes = (uint64_t)vm.swapouts * (uint64_t)vm_kernel_page_size;
	return 0;
}

static int ssd_list_pids(int *buf, int cap) {
	return proc_listallpids(buf, cap * (int)sizeof(int));
}

// One cgo call per sample: keeps only readable processes, compacting in place.
static int ssd_sample(int *pids, int n, uint64_t *written, uint64_t *start, uint64_t *memory) {
	int out = 0;
	for (int i = 0; i < n; i++) {
		struct rusage_info_v2 ri;
		if (pids[i] <= 0) continue;
		if (proc_pid_rusage(pids[i], RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) continue;
		pids[out] = pids[i];
		written[out] = ri.ri_diskio_byteswritten;
		start[out] = ri.ri_proc_start_abstime;
		memory[out] = ri.ri_phys_footprint;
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

// medium: 0 unknown, 1 solid state, 2 rotational.
static int ssd_disk_info(uint64_t id, char *name, int cap, int *medium) {
	io_service_t e = IOServiceGetMatchingService(0, IORegistryEntryIDMatching(id));
	if (e == 0) return -1;
	name[0] = 0;
	*medium = 0;
	CFTypeRef dc = IORegistryEntrySearchCFProperty(e, kIOServicePlane, CFSTR("Device Characteristics"),
		kCFAllocatorDefault, kIORegistryIterateRecursively | kIORegistryIterateParents);
	if (dc != NULL) {
		if (CFGetTypeID(dc) == CFDictionaryGetTypeID()) {
			CFTypeRef product = CFDictionaryGetValue((CFDictionaryRef)dc, CFSTR("Product Name"));
			if (product != NULL && CFGetTypeID(product) == CFStringGetTypeID())
				CFStringGetCString((CFStringRef)product, name, cap, kCFStringEncodingUTF8);
			CFTypeRef type = CFDictionaryGetValue((CFDictionaryRef)dc, CFSTR("Medium Type"));
			if (ssd_cfstring_is(type, CFSTR("Solid State"))) *medium = 1;
			else if (ssd_cfstring_is(type, CFSTR("Rotational"))) *medium = 2;
		}
		CFRelease(dc);
	}
	IOObjectRelease(e);
	return 0;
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
	memory  []uint64
	disk    []C.ssd_disk
	names   map[uint64]diskName
	diskGen uint32
	pathBuf []byte
	argBuf  []byte
}

func newSource() (*sysSource, error) {
	return &sysSource{
		pids:    make([]int32, 2048),
		written: make([]uint64, 2048),
		start:   make([]uint64, 2048),
		memory:  make([]uint64, 2048),
		disk:    make([]C.ssd_disk, 32),
		names:   make(map[uint64]diskName, 4),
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
		s.memory = make([]uint64, size)
	}
	if n == 0 {
		return dst, nil
	}
	got := int(C.ssd_sample(
		(*C.int)(unsafe.Pointer(&s.pids[0])), C.int(n),
		(*C.uint64_t)(unsafe.Pointer(&s.written[0])),
		(*C.uint64_t)(unsafe.Pointer(&s.start[0])),
		(*C.uint64_t)(unsafe.Pointer(&s.memory[0]))))
	for i := 0; i < got; i++ {
		dst = append(dst, procCounter{PID: s.pids[i], Start: s.start[i], Written: s.written[i], Memory: s.memory[i]})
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
	s.diskGen++
	for i := 0; i < n; i++ {
		d := s.disk[i]
		dst = append(dst, diskCounter{
			ID:      strconv.FormatUint(uint64(d.id), 16),
			Written: uint64(d.written),
			Name:    s.diskName(uint64(d.id), d.external != 0),
		})
	}
	for id, e := range s.names {
		if e.seen != s.diskGen {
			delete(s.names, id)
		}
	}
	return dst, nil
}

func (s *sysSource) swapWritten() (uint64, bool) {
	var b C.uint64_t
	if C.ssd_swapouts(&b) != 0 {
		return 0, false
	}
	return uint64(b), true
}

type diskName struct {
	label string
	seen  uint32
}

// diskName looks a disk up once; registry IDs are not reused while the
// system runs, so a cached name can't go stale.
func (s *sysSource) diskName(id uint64, external bool) string {
	e, ok := s.names[id]
	if !ok {
		var buf [128]C.char
		var medium C.int
		if C.ssd_disk_info(C.uint64_t(id), &buf[0], C.int(len(buf)), &medium) == 0 {
			e.label = diskLabel(external, mediumNames[int(medium)], C.GoString(&buf[0]))
		} else {
			e.label = diskLabel(external, "", "")
		}
	}
	e.seen = s.diskGen
	s.names[id] = e
	return e.label
}

var mediumNames = map[int]string{1: "SSD", 2: "hard disk"}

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
	id.Key, id.Group, id.Label = key, name, programLabel(path, args, name)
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

const notifyScript = `on run argv
	display notification (item 2 of argv) with title (item 1 of argv)
end run`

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
	// bootout returns before launchd has finished removing the old agent, and
	// bootstrap fails with an I/O error until it has.
	var out []byte
	for attempt := 0; ; attempt++ {
		if out, err = exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err == nil {
			break
		}
		if attempt == 10 {
			return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
		}
		time.Sleep(500 * time.Millisecond)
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
