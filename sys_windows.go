//go:build windows && (amd64 || arm64)

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

const visibilityNote = "Per-process numbers are write requests (files, plus pipes and some devices). The All disks line is physical disk writes."

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemDirectoryW        = kernel32.NewProc("GetSystemDirectoryW")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procCreateMutexW               = kernel32.NewProc("CreateMutexW")
	procSetConsoleMode             = kernel32.NewProc("SetConsoleMode")

	ntdll                         = systemDLL("ntdll.dll")
	procNtQuerySystemInformation  = ntdll.NewProc("NtQuerySystemInformation")
	procNtQueryInformationProcess = ntdll.NewProc("NtQueryInformationProcess")

	pdh                        = systemDLL("pdh.dll")
	procPdhOpenQueryW          = pdh.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounterW  = pdh.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData    = pdh.NewProc("PdhCollectQueryData")
	procPdhGetRawCounterArrayW = pdh.NewProc("PdhGetRawCounterArrayW")
	procPdhCloseQuery          = pdh.NewProc("PdhCloseQuery")

	setupapi                              = systemDLL("setupapi.dll")
	procSetupDiGetClassDevsW              = setupapi.NewProc("SetupDiGetClassDevsW")
	procSetupDiEnumDeviceInterfaces       = setupapi.NewProc("SetupDiEnumDeviceInterfaces")
	procSetupDiGetDeviceInterfaceDetailW  = setupapi.NewProc("SetupDiGetDeviceInterfaceDetailW")
	procSetupDiGetDeviceRegistryPropertyW = setupapi.NewProc("SetupDiGetDeviceRegistryPropertyW")
	procSetupDiDestroyDeviceInfoList      = setupapi.NewProc("SetupDiDestroyDeviceInfoList")

	user32          = systemDLL("user32.dll")
	procMessageBoxW = user32.NewProc("MessageBoxW")

	advapi32            = systemDLL("advapi32.dll")
	procRegOpenKeyExW   = advapi32.NewProc("RegOpenKeyExW")
	procRegCreateKeyExW = advapi32.NewProc("RegCreateKeyExW")
	procRegSetValueExW  = advapi32.NewProc("RegSetValueExW")
	procRegDeleteValueW = advapi32.NewProc("RegDeleteValueW")
	procRegCloseKey     = advapi32.NewProc("RegCloseKey")
)

// systemDLL loads by absolute System32 path so a DLL planted next to the
// executable can't be picked up instead.
func systemDLL(name string) *syscall.LazyDLL {
	return syscall.NewLazyDLL(filepath.Join(systemDirectory(), name))
}

var systemDirectory = sync.OnceValue(func() string {
	buf := make([]uint16, syscall.MAX_PATH)
	n, _, _ := procGetSystemDirectoryW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || int(n) >= len(buf) {
		return filepath.Join(os.Getenv("SystemRoot"), "System32")
	}
	return syscall.UTF16ToString(buf[:n])
})

const (
	systemProcessInformationClass = 5
	processCommandLineInformation = 60
	statusInfoLengthMismatch      = 0xC0000004
	statusBufferOverflow          = 0x80000005
	statusBufferTooSmall          = 0xC0000023
	maxSnapshotBytes              = 64 << 20

	processTerminate               = 0x0001
	processQueryLimitedInformation = 0x1000

	pdhMoreData        = 0x800007D2
	pdhCStatusValid    = 0
	pdhCStatusNewData  = 1
	errorAlreadyExists = 183
)

type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        uintptr
}

// Layout of SYSTEM_PROCESS_INFORMATION on 64-bit Windows (0x100 bytes).
type systemProcessInformation struct {
	NextEntryOffset              uint32
	NumberOfThreads              uint32
	WorkingSetPrivateSize        int64
	HardFaultCount               uint32
	NumberOfThreadsHighWatermark uint32
	CycleTime                    uint64
	CreateTime                   int64
	UserTime                     int64
	KernelTime                   int64
	ImageName                    unicodeString
	BasePriority                 int32
	UniqueProcessID              uintptr
	InheritedFromUniqueProcessID uintptr
	HandleCount                  uint32
	SessionID                    uint32
	UniqueProcessKey             uintptr
	PeakVirtualSize              uintptr
	VirtualSize                  uintptr
	PageFaultCount               uint32
	PeakWorkingSetSize           uintptr
	WorkingSetSize               uintptr
	QuotaPeakPagedPoolUsage      uintptr
	QuotaPagedPoolUsage          uintptr
	QuotaPeakNonPagedPoolUsage   uintptr
	QuotaNonPagedPoolUsage       uintptr
	PagefileUsage                uintptr
	PeakPagefileUsage            uintptr
	PrivatePageCount             uintptr
	ReadOperationCount           int64
	WriteOperationCount          int64
	OtherOperationCount          int64
	ReadTransferCount            int64
	WriteTransferCount           int64
	OtherTransferCount           int64
}

const spiSize = unsafe.Sizeof(systemProcessInformation{})

// Fails to compile if the struct is not exactly 0x100 bytes.
var _ = [1]struct{}{}[spiSize-0x100]

type pdhRawCounter struct {
	CStatus     uint32
	TimeStamp   [2]uint32
	FirstValue  int64
	SecondValue int64
	MultiCount  uint32
}

type pdhRawCounterItem struct {
	Name     uintptr
	RawValue pdhRawCounter
}

type sysSource struct {
	snapshot    []uint64 // uint64 backing keeps entries 8-byte aligned
	snapshotLen int
	query       uintptr
	counter     uintptr
	pdhErr      error
	pdhBuf      []uint64
	pathBuf     []uint16
	cmdBuf      []uint64
	diskKinds   map[string]diskKindEntry
	diskGen     uint32
	descBuf     [128]uint64
}

type diskKind int

const (
	diskInternal diskKind = iota
	diskExternal
	diskVirtual // VHDs and other virtual disks: their writes land on a physical disk too
)

type diskKindEntry struct {
	kind  diskKind
	label string
	id    string // instance plus drive identity: PDH reuses instance names for other drives
	drive driveIdentity
	last  uint64
	seen  uint32
}

func newSource() (*sysSource, error) {
	s := &sysSource{
		snapshot:  make([]uint64, (512<<10)/8),
		pathBuf:   make([]uint16, 1024),
		cmdBuf:    make([]uint64, 512),
		diskKinds: make(map[string]diskKindEntry, 4),
	}
	s.pdhErr = s.openDiskCounter()
	return s, nil
}

func (s *sysSource) openDiskCounter() error {
	if err := pdh.Load(); err != nil {
		return err
	}
	if rc, _, _ := procPdhOpenQueryW.Call(0, 0, uintptr(unsafe.Pointer(&s.query))); rc != 0 {
		return fmt.Errorf("PdhOpenQuery: 0x%x", rc)
	}
	path, _ := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\Disk Write Bytes/sec`)
	if rc, _, _ := procPdhAddEnglishCounterW.Call(s.query, uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&s.counter))); rc != 0 {
		procPdhCloseQuery.Call(s.query)
		s.query = 0
		return fmt.Errorf("PdhAddEnglishCounter: 0x%x", rc)
	}
	return nil
}

func (s *sysSource) close() {
	if s.query != 0 {
		procPdhCloseQuery.Call(s.query)
		s.query = 0
	}
}

func (s *sysSource) bytes() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(&s.snapshot[0])), len(s.snapshot)*8)
}

func (s *sysSource) refreshSnapshot() error {
	for {
		buf := s.bytes()
		var needed uint32
		status, _, _ := procNtQuerySystemInformation.Call(
			systemProcessInformationClass,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&needed)))
		if uint32(status) == statusInfoLengthMismatch {
			size := max(int(needed)+(64<<10), len(buf)*2)
			if size > maxSnapshotBytes {
				return errors.New("process snapshot too large")
			}
			s.snapshot = make([]uint64, (size+7)/8)
			continue
		}
		if status != 0 {
			s.snapshotLen = 0
			return fmt.Errorf("NtQuerySystemInformation: 0x%x", uint32(status))
		}
		s.snapshotLen = len(buf)
		if needed > 0 && int(needed) < len(buf) {
			s.snapshotLen = int(needed)
		}
		return nil
	}
}

// walk visits each entry of the last snapshot, stopping early if fn returns false.
func (s *sysSource) walk(fn func(info *systemProcessInformation) bool) {
	buf := s.bytes()[:s.snapshotLen]
	off := 0
	for off+int(spiSize) <= len(buf) {
		info := (*systemProcessInformation)(unsafe.Pointer(&buf[off]))
		if !fn(info) || info.NextEntryOffset == 0 {
			return
		}
		off += int(info.NextEntryOffset)
	}
}

func (s *sysSource) processes(dst []procCounter) ([]procCounter, error) {
	if err := s.refreshSnapshot(); err != nil {
		return dst, err
	}
	s.walk(func(info *systemProcessInformation) bool {
		if info.UniqueProcessID != 0 {
			dst = append(dst, procCounter{
				PID:     int32(info.UniqueProcessID),
				Start:   uint64(info.CreateTime),
				Written: uint64(info.WriteTransferCount),
			})
		}
		return true
	})
	return dst, nil
}

// imageName reads the name from the last snapshot, for processes we may not open.
func (s *sysSource) imageName(pid int32) string {
	buf := s.bytes()[:s.snapshotLen]
	base := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	name := ""
	s.walk(func(info *systemProcessInformation) bool {
		if int32(info.UniqueProcessID) != pid {
			return true
		}
		n := info.ImageName
		if n.Buffer < base || n.Length == 0 {
			return false
		}
		start := int(n.Buffer - base)
		end := start + int(n.Length)
		if end > len(buf) || start%2 != 0 {
			return false
		}
		chars := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[start])), int(n.Length)/2)
		name = string(utf16.Decode(chars))
		return false
	})
	return name
}

const webViewImage = "msedgewebview2.exe"

func (s *sysSource) identify(pid int32, start uint64) (procIdentity, bool) {
	id, ok := s.describe(pid, start)
	if !ok {
		return id, false
	}
	// WebView2 processes are shared runtime; charge them to the app hosting them.
	if strings.EqualFold(baseName(id.Path), webViewImage) {
		if host, ok := s.webViewHost(pid, start); ok {
			id.Key, id.Group = host.Key, host.Group
		} else {
			// Its host is gone or unknown: one WebView2 runtime serves many apps.
			id.Key = processScopedKey(id.Key, pid, start)
		}
	}
	return id, true
}

func (s *sysSource) describe(pid int32, start uint64) (procIdentity, bool) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		if name := s.imageName(pid); name != "" {
			// Without opening the process its program is unknown: show the
			// name but never merge it with other processes of that name.
			return procIdentity{Path: name, Group: name, Key: processScopedKey(name, pid, start)}, true
		}
		return procIdentity{}, false
	}
	defer syscall.CloseHandle(h)
	if !sameProcess(h, start) {
		return procIdentity{}, false
	}
	path := s.imagePath(h)
	if path == "" {
		path = s.imageName(pid)
	}
	args := s.commandLine(h)
	id := procIdentity{Path: path}
	if len(args) > 0 {
		id.Cmdline = truncate(strings.Join(args, " "), 300)
		args[0] = path // argv[0] is caller-chosen on Windows; the image path is authoritative
	}
	key, name, perProcess := groupIdentity(path, args)
	if perProcess {
		key = processScopedKey(key, pid, start)
	}
	id.Key, id.Group = key, name
	return id, true
}

func (s *sysSource) imagePath(h syscall.Handle) string {
	size := uint32(len(s.pathBuf))
	ok, _, _ := procQueryFullProcessImageNameW.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&s.pathBuf[0])), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return ""
	}
	return syscall.UTF16ToString(s.pathBuf[:size])
}

func (s *sysSource) commandLine(h syscall.Handle) []string {
	for attempt := 0; attempt < 3; attempt++ {
		var needed uint32
		status, _, _ := procNtQueryInformationProcess.Call(uintptr(h), processCommandLineInformation,
			uintptr(unsafe.Pointer(&s.cmdBuf[0])), uintptr(len(s.cmdBuf)*8), uintptr(unsafe.Pointer(&needed)))
		switch uint32(status) {
		case 0:
			return s.parseCommandLine()
		case statusInfoLengthMismatch, statusBufferOverflow, statusBufferTooSmall:
			size := max(int(needed), len(s.cmdBuf)*16)
			if size > 1<<20 {
				return nil
			}
			s.cmdBuf = make([]uint64, (size+7)/8)
		default:
			return nil
		}
	}
	return nil
}

func (s *sysSource) parseCommandLine() []string {
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&s.cmdBuf[0])), len(s.cmdBuf)*8)
	us := (*unicodeString)(unsafe.Pointer(&s.cmdBuf[0]))
	base := uintptr(unsafe.Pointer(&raw[0]))
	if us.Length == 0 || us.Buffer < base || (us.Buffer-base)%2 != 0 {
		return nil
	}
	start := int(us.Buffer - base)
	if start+int(us.Length) > len(raw) {
		return nil
	}
	chars := unsafe.Slice((*uint16)(unsafe.Pointer(&raw[start])), int(us.Length)/2)
	line := make([]uint16, len(chars)+1)
	copy(line, chars)
	var argc int32
	argv, err := syscall.CommandLineToArgv(&line[0], &argc)
	if err != nil {
		return nil
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(argv)))
	args := make([]string, 0, min(int(argc), 16))
	for i := 0; i < int(argc) && i < 64; i++ {
		args = append(args, syscall.UTF16ToString((*argv[i])[:]))
	}
	return args
}

type snapshotEntry struct {
	parent int32
	create uint64
	name   string
}

func (s *sysSource) entry(pid int32) (snapshotEntry, bool) {
	var e snapshotEntry
	found := false
	s.walk(func(info *systemProcessInformation) bool {
		if int32(info.UniqueProcessID) != pid {
			return true
		}
		e = snapshotEntry{parent: int32(info.InheritedFromUniqueProcessID), create: uint64(info.CreateTime)}
		found = true
		return false
	})
	if found {
		e.name = s.imageName(pid)
	}
	return e, found
}

// webViewHost walks up past WebView2's own processes to the app that started them.
func (s *sysSource) webViewHost(pid int32, start uint64) (procIdentity, bool) {
	child, childStart := pid, start
	for depth := 0; depth < 6; depth++ {
		e, ok := s.entry(child)
		if !ok || e.parent == 0 {
			return procIdentity{}, false
		}
		parent, ok := s.entry(e.parent)
		// A parent created after the child means the parent PID was reused.
		if !ok || parent.create > childStart {
			return procIdentity{}, false
		}
		if !strings.EqualFold(parent.name, webViewImage) {
			id, ok := s.describe(e.parent, parent.create)
			return id, ok && id.Key != ""
		}
		child, childStart = e.parent, parent.create
	}
	return procIdentity{}, false
}

func sameProcess(h syscall.Handle, start uint64) bool {
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return false
	}
	return uint64(creation.HighDateTime)<<32|uint64(creation.LowDateTime) == start
}

// swapWritten is not read on Windows: paging writes show in the disk totals only.
func (s *sysSource) swapWritten() (uint64, bool) { return 0, false }

func (s *sysSource) disks(dst []diskCounter, includeExternal bool) ([]diskCounter, error) {
	if s.pdhErr != nil {
		return dst, s.pdhErr
	}
	if rc, _, _ := procPdhCollectQueryData.Call(s.query); rc != 0 {
		return dst, fmt.Errorf("PdhCollectQueryData: 0x%x", rc)
	}
	buf, count, err := s.rawCounterArray()
	if err != nil {
		return dst, err
	}
	s.diskGen++
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), len(buf)*8)
	itemSize := int(unsafe.Sizeof(pdhRawCounterItem{}))
	if int(count)*itemSize > len(raw) {
		return dst, errors.New("PdhGetRawCounterArray returned a short buffer")
	}
	items := unsafe.Slice((*pdhRawCounterItem)(unsafe.Pointer(&buf[0])), count)
	for _, item := range items {
		if item.RawValue.CStatus != pdhCStatusValid && item.RawValue.CStatus != pdhCStatusNewData {
			continue
		}
		name := utf16At(raw, item.Name)
		if name == "" || name == "_Total" || item.RawValue.FirstValue < 0 {
			continue
		}
		written := uint64(item.RawValue.FirstValue)
		e := s.diskKind(name, written)
		if e.kind == diskVirtual || (e.kind == diskExternal && !includeExternal) {
			continue
		}
		dst = append(dst, diskCounter{ID: e.id, Written: written, Name: e.label})
	}
	for name, e := range s.diskKinds {
		if e.seen != s.diskGen {
			delete(s.diskKinds, name)
		}
	}
	return dst, nil
}

// rawCounterArray retries because a disk can appear between the size query and the read.
func (s *sysSource) rawCounterArray() ([]uint64, uint32, error) {
	for attempt := 0; attempt < 3; attempt++ {
		var size, count uint32
		rc, _, _ := procPdhGetRawCounterArrayW.Call(s.counter, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
		if rc != pdhMoreData {
			return nil, 0, fmt.Errorf("PdhGetRawCounterArray size: 0x%x", rc)
		}
		words := (int(size) + 7) / 8
		if cap(s.pdhBuf) < words {
			s.pdhBuf = make([]uint64, words)
		}
		buf := s.pdhBuf[:words]
		size = uint32(len(buf) * 8)
		rc, _, _ = procPdhGetRawCounterArrayW.Call(s.counter, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buf[0])))
		if rc == 0 {
			return buf, count, nil
		}
		if rc != pdhMoreData {
			return nil, 0, fmt.Errorf("PdhGetRawCounterArray: 0x%x", rc)
		}
	}
	return nil, 0, errors.New("PdhGetRawCounterArray: disks kept changing")
}

// diskKind asks again when the counter goes backwards or the drive's
// identity changed: PDH can give a drive swapped in between polls the same instance.
func (s *sysSource) diskKind(instance string, written uint64) diskKindEntry {
	e, ok := s.diskKinds[instance]
	num, numbered := diskNumber(instance)
	if !ok || written < e.last || (numbered && !s.sameDrive(num, e.drive)) {
		e = diskKindEntry{kind: diskInternal}
		if numbered {
			e.kind, e.drive = physicalDriveKind(num)
		}
		e.id = instance + "|" + e.drive.key()
		e.label = diskLabel(e.kind == diskExternal, "disk", e.drive.model)
		if letters := strings.TrimLeft(instance, "0123456789 "); letters != "" {
			e.label += " (" + letters + ")"
		}
	}
	e.last = written
	e.seen = s.diskGen
	s.diskKinds[instance] = e
	return e
}

// diskNumber reads N from PDH instance names like "0 C:" or "1".
func diskNumber(instance string) (int, bool) {
	n, digits := 0, 0
	for _, c := range instance {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		digits++
	}
	return n, digits > 0
}

const ioctlStorageQueryProperty = 0x2D1400

// storageDescriptor asks the storage stack about a drive; opening with no
// access rights needs no administrator privileges.
func storageDescriptor(num int, out *[128]uint64) ([]byte, bool) {
	path, _ := syscall.UTF16PtrFromString(fmt.Sprintf(`\\.\PhysicalDrive%d`, num))
	h, err := syscall.CreateFile(path, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, false
	}
	defer syscall.CloseHandle(h)
	var query [3]uint32 // StorageDeviceProperty, PropertyStandardQuery, AdditionalParameters
	var returned uint32
	err = syscall.DeviceIoControl(h, ioctlStorageQueryProperty, (*byte)(unsafe.Pointer(&query[0])), uint32(unsafe.Sizeof(query)),
		(*byte)(unsafe.Pointer(&out[0])), uint32(unsafe.Sizeof(*out)), &returned, nil)
	if err != nil || returned < 32 {
		return nil, false
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&out[0])), returned), true
}

func physicalDriveKind(num int) (diskKind, driveIdentity) {
	var out [128]uint64
	desc, ok := storageDescriptor(num, &out)
	if !ok {
		return diskInternal, driveIdentity{}
	}
	id := driveIdentity{
		model:  string(descriptorField(desc, 16)),
		serial: string(descriptorField(desc, 24)),
		bus:    binary.LittleEndian.Uint32(desc[28:32]),
	}
	removable := desc[10] != 0
	switch id.bus {
	case busTypeVirtual, busTypeFileBackedVirtual:
		return diskVirtual, id
	case busType1394, busTypeUSB, busTypeSD, busTypeMMC:
		return diskExternal, id
	}
	if removable || removableDevice(num) {
		return diskExternal, id
	}
	return diskInternal, id
}

// sameDrive checks the drive's identity cheaply on every poll: a drive swapped
// in under the same instance between polls is otherwise indistinguishable.
func (s *sysSource) sameDrive(num int, id driveIdentity) bool {
	desc, ok := storageDescriptor(num, &s.descBuf)
	if !ok {
		return true
	}
	return id.matches(desc)
}

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type spDeviceInterfaceData struct {
	CbSize             uint32
	InterfaceClassGUID guid
	Flags              uint32
	Reserved           uintptr
}

type spDevinfoData struct {
	CbSize    uint32
	ClassGUID guid
	DevInst   uint32
	Reserved  uintptr
}

// Fail to compile if the SetupAPI structs don't match their 64-bit sizes.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(spDeviceInterfaceData{})-32]
	_ = [1]struct{}{}[unsafe.Sizeof(spDevinfoData{})-32]
)

var guidDevinterfaceDisk = guid{0x53f56307, 0xb6bf, 0x11d0, [8]byte{0x94, 0xf2, 0x00, 0xa0, 0xc9, 0x1e, 0xfb, 0x8b}}

const (
	digcfPresent             = 0x2
	digcfDeviceInterface     = 0x10
	spdrpRemovalPolicy       = 0x1F
	removalPolicyOrderly     = 2
	removalPolicySurprise    = 3
	ioctlStorageGetDeviceNum = 0x2D1080
	invalidHandleValue       = ^uintptr(0)
	detailDataHeaderSize     = 8 // SP_DEVICE_INTERFACE_DETAIL_DATA_W on 64-bit
)

// removableDevice reports whether Plug and Play expects the disk to be
// unplugged. That catches NVMe drives in Thunderbolt enclosures, whose bus
// type says NVMe just like an internal drive.
func removableDevice(diskNumber int) bool {
	set, _, _ := procSetupDiGetClassDevsW.Call(uintptr(unsafe.Pointer(&guidDevinterfaceDisk)), 0, 0, digcfPresent|digcfDeviceInterface)
	if set == invalidHandleValue {
		return false
	}
	defer procSetupDiDestroyDeviceInfoList.Call(set)
	for index := uint32(0); index < 256; index++ {
		iface := spDeviceInterfaceData{CbSize: uint32(unsafe.Sizeof(spDeviceInterfaceData{}))}
		ok, _, _ := procSetupDiEnumDeviceInterfaces.Call(set, 0, uintptr(unsafe.Pointer(&guidDevinterfaceDisk)), uintptr(index), uintptr(unsafe.Pointer(&iface)))
		if ok == 0 {
			return false
		}
		var detail [512]uint64
		*(*uint32)(unsafe.Pointer(&detail[0])) = detailDataHeaderSize
		info := spDevinfoData{CbSize: uint32(unsafe.Sizeof(spDevinfoData{}))}
		ok, _, _ = procSetupDiGetDeviceInterfaceDetailW.Call(set, uintptr(unsafe.Pointer(&iface)),
			uintptr(unsafe.Pointer(&detail[0])), uintptr(unsafe.Sizeof(detail)), 0, uintptr(unsafe.Pointer(&info)))
		if ok == 0 {
			continue
		}
		chars := unsafe.Slice((*uint16)(unsafe.Pointer(uintptr(unsafe.Pointer(&detail[0]))+4)), (int(unsafe.Sizeof(detail))-4)/2)
		if interfaceDiskNumber(chars) != diskNumber {
			continue
		}
		var policy, regType uint32
		ok, _, _ = procSetupDiGetDeviceRegistryPropertyW.Call(set, uintptr(unsafe.Pointer(&info)), spdrpRemovalPolicy,
			uintptr(unsafe.Pointer(&regType)), uintptr(unsafe.Pointer(&policy)), unsafe.Sizeof(policy), 0)
		return ok != 0 && (policy == removalPolicyOrderly || policy == removalPolicySurprise)
	}
	return false
}

// interfaceDiskNumber opens a disk interface path (NUL-terminated in chars)
// and returns its PhysicalDrive number, or -1.
func interfaceDiskNumber(chars []uint16) int {
	h, err := syscall.CreateFile(&chars[0], 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return -1
	}
	defer syscall.CloseHandle(h)
	var number [3]uint32 // DeviceType, DeviceNumber, PartitionNumber
	var returned uint32
	if err := syscall.DeviceIoControl(h, ioctlStorageGetDeviceNum, nil, 0, (*byte)(unsafe.Pointer(&number[0])), uint32(unsafe.Sizeof(number)), &returned, nil); err != nil {
		return -1
	}
	return int(number[1])
}

// utf16At reads a NUL-terminated UTF-16 string that PDH placed inside buf.
func utf16At(buf []byte, ptr uintptr) string {
	base := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	if ptr < base || ptr >= base+uintptr(len(buf)) || (ptr-base)%2 != 0 {
		return ""
	}
	start := int(ptr - base)
	chars := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[start])), (len(buf)-start)/2)
	for i, c := range chars {
		if c == 0 {
			return string(utf16.Decode(chars[:i]))
		}
	}
	return ""
}

func terminateProcess(pid int32, start uint64) error {
	h, err := syscall.OpenProcess(processTerminate|processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	if !sameProcess(h, start) {
		return errProcessGone
	}
	return syscall.TerminateProcess(h, 1)
}

func acquireSingleInstance(string) (func(), error) {
	name, _ := syscall.UTF16PtrFromString(`Local\SSDWriteWatcher`)
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return nil, fmt.Errorf("CreateMutex: %v", err)
	}
	if errno, ok := err.(syscall.Errno); ok && errno == errorAlreadyExists {
		syscall.CloseHandle(syscall.Handle(h))
		return nil, errAlreadyRunning
	}
	return func() { syscall.CloseHandle(syscall.Handle(h)) }, nil
}

const (
	mbOK              = 0x0
	mbOKCancel        = 0x1
	mbYesNoCancel     = 0x3
	mbIconWarning     = 0x30
	mbIconInformation = 0x40
	mbDefButton2      = 0x100
	mbSystemModal     = 0x1000
	mbSetForeground   = 0x10000
	mbTopmost         = 0x40000

	idOK     = 1
	idCancel = 2
	idYes    = 6
	idNo     = 7
)

func messageBox(title, text string, flags uintptr) int {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(title, "\x00", ""))
	m, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(text, "\x00", ""))
	rc, _, _ := procMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), flags|mbSystemModal|mbSetForeground|mbTopmost)
	return int(rc)
}

func prompt(a alert, canQuit bool) choice {
	title, message := a.title(), a.message()
	if canQuit {
		text := message + "\nYes: quit these processes now\nNo: remind me later\nCancel: mute this app for 24 hours"
		switch messageBox(title, text, mbYesNoCancel|mbIconWarning|mbDefButton2) {
		case idYes:
			return choiceQuit
		case idNo:
			return choiceRemind
		case idCancel:
			return choiceMute
		}
		return choiceDismissed
	}
	text := message + "\nOK: remind me later\nCancel: mute for 24 hours"
	switch messageBox(title, text, mbOKCancel|mbIconWarning) {
	case idOK:
		return choiceRemind
	case idCancel:
		return choiceMute
	}
	return choiceDismissed
}

func runAlertWindow() error {
	return errors.New("alert-window is only used on macOS")
}

func notify(title, message string) {
	messageBox(title, message, mbOK|mbIconInformation)
}

var enableVT = sync.OnceValue(func() bool {
	h := syscall.Handle(os.Stdout.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(h, &mode); err != nil {
		return false
	}
	const enableVirtualTerminalProcessing = 0x4
	ok, _, _ := procSetConsoleMode.Call(uintptr(h), uintptr(mode|enableVirtualTerminalProcessing))
	return ok != 0
})

func clearScreen() {
	if enableVT() {
		os.Stdout.WriteString("\033[H\033[2J")
	} else {
		os.Stdout.WriteString("\n" + strings.Repeat("-", 80) + "\n")
	}
}
