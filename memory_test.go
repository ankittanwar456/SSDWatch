package main

import (
	"strings"
	"testing"
	"time"
)

func (f *fakeSource) use(pid int32, memory uint64) {
	for i := range f.procs {
		if f.procs[i].PID == pid {
			f.procs[i].Memory = memory
			return
		}
	}
	f.procs = append(f.procs, procCounter{PID: pid, Start: 1, Memory: memory})
}

func swapMonitor() (*monitor, *fakeSource, time.Time) {
	m, src := newTestMonitor()
	src.ids[70] = procIdentity{Key: "emu", Group: "qemu", Label: "Android Emulator", Cmdline: "qemu -avd Phone"}
	src.ids[71] = procIdentity{Key: "chat", Group: "Chat", Path: "/Applications/Chat.app/Chat"}
	src.ids[72] = procIdentity{Key: "chat", Group: "Chat", Path: "/Applications/Chat.app/Helper"}
	src.diskList = []diskCounter{{ID: "d", Written: 0}}
	return m, src, time.Unix(1_700_000_000, 0)
}

func mustSample(t *testing.T, m *monitor, now time.Time) {
	t.Helper()
	if err := m.sample(now); err != nil {
		t.Fatal(err)
	}
}

func TestSwapWarningNamesTheMemoryUsers(t *testing.T) {
	m, src, now := swapMonitor()
	src.use(71, 900<<20)
	src.use(72, 300<<20)
	src.use(73, 100<<20)
	mustSample(t, m, now)

	src.use(70, 6<<30)
	src.swap += gb(30)
	src.diskList[0].Written += gb(35)
	now = now.Add(10 * time.Second)
	mustSample(t, m, now)

	// It quits before the warning is read, and still has to be named.
	src.remove(70)
	now = now.Add(10 * time.Second)
	mustSample(t, m, now)

	a := m.evaluateDisk(now)
	if a == nil {
		t.Fatal("expected a disk warning")
	}
	want := []memoryUse{
		{"Android Emulator (has quit)", "qemu -avd Phone", 6 << 30},
		{"Chat", "/Applications/Chat.app/Chat", 1200 << 20},
	}
	if len(a.Memory) != len(want) || a.Memory[0] != want[0] || a.Memory[1] != want[1] {
		t.Fatalf("memory users = %+v, want %+v", a.Memory, want)
	}
	if s := a.summary(); !strings.Contains(s, "Android Emulator (has quit) 6.0 GB") {
		t.Errorf("history line misses the memory users: %s", s)
	}
	if !strings.Contains(a.message(), "Android Emulator (has quit): 6.0 GB") {
		t.Error("dialog text misses the memory users")
	}
	v := newAlertView(*a, false)
	found := false
	for _, l := range v.Lists {
		found = found || len(l.Rows) == 2 && l.Rows[0].Name == "Android Emulator (has quit)" && l.Rows[0].Amount == "6.0 GB"
	}
	if !found {
		t.Errorf("window misses the memory list: %+v", v.Lists)
	}
}

func TestMemoryIsOnlyBlamedForSwap(t *testing.T) {
	m, src, now := swapMonitor()
	src.use(70, 6<<30)
	mustSample(t, m, now)
	now = now.Add(10 * time.Second)
	src.diskList[0].Written += gb(35)
	mustSample(t, m, now)
	if a := m.evaluateDisk(now); a == nil || a.Memory != nil {
		t.Fatalf("no swapping happened, got %+v", a)
	}

	src.swap += gb(2)
	now = now.Add(10 * time.Second)
	mustSample(t, m, now)
	if a := m.evaluateDisk(now); a == nil || a.Memory != nil || strings.Contains(a.summary(), "swap") {
		t.Fatalf("swap was a small part of the writes, got %+v", a)
	}
}

func TestMemoryPeaksExpire(t *testing.T) {
	m, src, now := swapMonitor()
	src.use(70, 6<<30)
	mustSample(t, m, now)
	src.swap += gb(1)
	now = now.Add(10 * time.Second)
	mustSample(t, m, now)
	if got := m.swappingMemory(now.Unix(), true, 5); len(got) != 1 {
		t.Fatalf("expected one memory user, got %+v", got)
	}
	src.remove(70)
	now = now.Add(2 * time.Hour)
	mustSample(t, m, now)
	if got := m.swappingMemory(now.Unix(), true, 5); len(got) != 0 {
		t.Errorf("hour list kept an old peak: %+v", got)
	}
	if got := m.swappingMemory(now.Unix(), false, 5); len(got) != 1 {
		t.Errorf("day list lost a peak from today: %+v", got)
	}
	now = now.Add(25 * time.Hour)
	mustSample(t, m, now)
	m.prune(now)
	if len(m.groups) != 0 {
		t.Errorf("a finished app was kept forever: %d groups", len(m.groups))
	}
}

func TestMemoryPeakLastsAsLongAsItsSwap(t *testing.T) {
	m, src, start := swapMonitor()
	start = start.Truncate(time.Hour).Add(4 * time.Minute)
	src.use(70, 6<<30)
	mustSample(t, m, start)
	src.swap += gb(1)
	mustSample(t, m, start.Add(10*time.Second))
	for i := 0; i < 70; i++ {
		at := start.Add(time.Duration(i)*time.Minute + 20*time.Second)
		swapped := m.swapTotal(at.Unix(), true) > 0
		named := len(m.swappingMemory(at.Unix(), true, 5)) > 0
		if swapped != named {
			t.Fatalf("after %d min: swap counted %v, memory user named %v", i, swapped, named)
		}
	}
}

func TestWindowPeakAfterRaise(t *testing.T) {
	w := newWindow(3, 10)
	w.raise(100, 5)
	w.raise(101, 9)
	w.raise(102, 7)
	w.raise(110, 4)
	if got := w.peak(110); got != 9 {
		t.Errorf("peak = %d, want 9", got)
	}
	if got := w.total(110); got != 13 {
		t.Errorf("sum = %d, want 13", got)
	}
	if got := w.peak(130); got != 4 {
		t.Errorf("peak after the oldest bucket left = %d, want 4", got)
	}
}

func TestProgramLabel(t *testing.T) {
	java := "/opt/jdk/bin/java"
	gradle := append([]string{java}, strings.Fields(strings.Repeat("--add-opens=java.base/java.lang=ALL-UNNAMED ", 12)+
		"-Xmx4096m -cp /g/gradle-daemon-main.jar org.gradle.launcher.daemon.bootstrap.GradleDaemon 8.14.3")...)
	cases := []struct {
		path  string
		args  []string
		group string
		want  string
	}{
		{"/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless", []string{"qemu", "-avd", "Phone"}, "qemu Phone", "Android Emulator"},
		{java, gradle, "java GradleDaemon", "Gradle (builds)"},
		{"/usr/local/bin/node", []string{"node", "--max-old-space-size=8192", "/srv/gateway/dist/index.js", "serve"}, "node index.js", "gateway (node)"},
		{"/usr/local/bin/node", []string{"node", "/srv/site/node_modules/.bin/expo", "start"}, "node expo", "node expo"},
		{"/usr/local/bin/node", []string{"node", "-e", "1"}, "node", "node"},
		{"/usr/local/bin/node", []string{"node", "index.js"}, "node index.js", "node index.js"},
		{"/Applications/Chat.app/Contents/MacOS/Chat", []string{"Chat"}, "Chat", "Chat"},
	}
	for _, c := range cases {
		if got := programLabel(c.path, c.args, c.group); got != c.want {
			t.Errorf("programLabel(%s) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestFormatMemory(t *testing.T) {
	for in, want := range map[uint64]string{300 << 20: "300 MB", 6 << 30: "6.0 GB", 0: "0 MB"} {
		if got := formatMemory(in); got != want {
			t.Errorf("formatMemory(%d) = %q, want %q", in, got, want)
		}
	}
}
