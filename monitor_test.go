package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeSource struct {
	swap     uint64
	fail     bool
	procs    []procCounter
	diskList []diskCounter
	ids      map[int32]procIdentity
}

func (f *fakeSource) processes(dst []procCounter) ([]procCounter, error) {
	if f.fail {
		return dst, errors.New("snapshot failed")
	}
	return append(dst, f.procs...), nil
}

func (f *fakeSource) disks(dst []diskCounter, _ bool) ([]diskCounter, error) {
	return append(dst, f.diskList...), nil
}

func (f *fakeSource) swapWritten() (uint64, bool) { return f.swap, true }

func (f *fakeSource) identify(pid int32, _ uint64) (procIdentity, bool) {
	id, ok := f.ids[pid]
	return id, ok
}

func (f *fakeSource) set(pid int32, start, written uint64) {
	for i := range f.procs {
		if f.procs[i].PID == pid {
			f.procs[i].Start, f.procs[i].Written = start, written
			return
		}
	}
	f.procs = append(f.procs, procCounter{PID: pid, Start: start, Written: written})
}

func (f *fakeSource) remove(pid int32) {
	for i := range f.procs {
		if f.procs[i].PID == pid {
			f.procs = append(f.procs[:i], f.procs[i+1:]...)
			return
		}
	}
}

func testConfig() config {
	cfg := defaultConfig()
	cfg.AppHourLimitGB = 10
	cfg.AppDayLimitGB = 50
	cfg.DiskHourLimitGB = 30
	cfg.DiskDayLimitGB = 200
	return cfg
}

func newTestMonitor() (*monitor, *fakeSource) {
	src := &fakeSource{ids: map[int32]procIdentity{
		10: {Group: "Runaway", Path: "/Applications/Runaway.app/Contents/MacOS/Runaway"},
		11: {Group: "Runaway", Path: "/Applications/Runaway.app/Contents/MacOS/Runaway Helper"},
		20: {Group: "Quiet", Path: "/usr/bin/quiet"},
	}}
	return newMonitor(src, testConfig(), 999), src
}

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestPreexistingWritesAreNotCounted(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, gb(500))
	src.diskList = []diskCounter{{ID: "d", Written: gb(9000)}}
	m.sample(t0)
	if alerts := m.evaluate(t0); len(alerts) != 0 {
		t.Fatalf("history before start must not alert, got %+v", alerts)
	}
}

func TestHelpersAddUpToOneAppAlert(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, 0)
	src.set(11, 1, 0)
	src.set(20, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(6))
	src.set(11, 1, gb(5))
	src.set(20, 1, gb(1))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 || alerts[0].Group != "Runaway" || alerts[0].Bytes != gb(11) {
		t.Fatalf("want one Runaway alert for 11 GB, got %+v", alerts)
	}
	if len(alerts[0].Targets) != 2 || alerts[0].Targets[0].PID != 10 {
		t.Fatalf("want both helpers as targets, biggest first: %+v", alerts[0].Targets)
	}
	if alerts[0].Rate != float64(gb(11))/10 {
		t.Fatalf("rate %v", alerts[0].Rate)
	}
}

func TestNewProcessCountsAllItsWrites(t *testing.T) {
	m, src := newTestMonitor()
	m.sample(t0)
	src.set(10, 7, gb(12))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	if alerts := m.evaluate(now); len(alerts) != 1 {
		t.Fatalf("a process born after priming must count fully, got %+v", alerts)
	}
}

func TestShortLivedProcessesAccumulateInGroup(t *testing.T) {
	m, src := newTestMonitor()
	m.sample(t0)
	now := t0
	for i := 0; i < 6; i++ {
		now = now.Add(10 * time.Second)
		src.set(10, uint64(100+i), gb(2))
		m.sample(now)
		src.remove(10)
	}
	now = now.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 || alerts[0].Bytes != gb(12) {
		t.Fatalf("want 12 GB across exited processes, got %+v", alerts)
	}
	if len(alerts[0].Targets) != 0 {
		t.Fatalf("exited processes must not be targets: %+v", alerts[0].Targets)
	}
}

func TestPIDReuseResetsBaseline(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, gb(400))
	m.sample(t0)
	src.set(10, 2, gb(1))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	if got := m.groups["Runaway"].hour.total(now.Unix()); got != gb(1) {
		t.Fatalf("reused pid should count only the new process: %d", got)
	}
}

func TestSnoozeMuteAndIgnore(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(15))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 {
		t.Fatalf("expected alert, got %d", len(alerts))
	}
	m.setPrompting(alerts[0], true)
	if again := m.evaluate(now.Add(time.Second)); len(again) != 0 {
		t.Fatal("must not alert while a dialog is open")
	}
	m.snooze(alerts[0], now.Add(time.Hour))
	if again := m.evaluate(now.Add(30 * time.Minute)); len(again) != 0 {
		t.Fatal("must not alert while snoozed")
	}
	src.set(10, 1, gb(30))
	later := now.Add(61 * time.Minute)
	m.sample(later)
	if again := m.evaluate(later); len(again) != 1 {
		t.Fatal("should alert again after snooze when still writing")
	}
	m.cfg.Ignore = []string{"runaway"}
	m.groups["Runaway"].prompting = false
	if again := m.evaluate(later); len(again) != 0 {
		t.Fatal("ignored app must not alert")
	}
}

func TestDayLimitAndWindowExpiry(t *testing.T) {
	m, src := newTestMonitor()
	src.set(20, 1, 0)
	m.sample(t0)
	now := t0
	var written uint64
	for h := 0; h < 10; h++ {
		now = now.Add(time.Hour)
		written += gb(6)
		src.set(20, 1, written)
		m.sample(now)
	}
	alerts := m.evaluate(now)
	if len(alerts) != 1 || alerts[0].WindowLabel != "the last 24 hours" {
		t.Fatalf("want a day-limit alert, got %+v", alerts)
	}
	quiet := now.Add(25 * time.Hour)
	m.sample(quiet)
	if got := m.groups["Quiet"].day.total(quiet.Unix()); got != 0 {
		t.Fatalf("day window should be empty after 25h, got %d", got)
	}
}

func TestDiskAlertAndHotplug(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{{ID: "a", Written: gb(100)}}
	m.sample(t0)
	src.diskList = []diskCounter{{ID: "a", Written: gb(110)}, {ID: "usb", Written: gb(5000)}}
	now := t0.Add(10 * time.Second)
	m.sample(now)
	if got := m.disk.hour.total(now.Unix()); got != gb(10) {
		t.Fatalf("hot-plugged disk history must be ignored, got %s", formatBytes(got))
	}
	src.diskList = []diskCounter{{ID: "a", Written: gb(140)}, {ID: "usb", Written: gb(5000)}}
	now = now.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 || alerts[0].Kind != alertDisk {
		t.Fatalf("want disk alert, got %+v", alerts)
	}
}

func TestAutoQuit(t *testing.T) {
	m, src := newTestMonitor()
	m.cfg.AutoQuitProcessHourLimitGB = 12
	src.set(10, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(13))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 || !alerts[0].AutoQuit || len(alerts[0].Targets) != 1 {
		t.Fatalf("want auto-quit alert with a target, got %+v", alerts)
	}
}

func TestGroupPrunedOnlyWhenIdle(t *testing.T) {
	m, src := newTestMonitor()
	src.set(20, 1, 0)
	m.sample(t0)
	src.set(20, 1, 100)
	m.sample(t0.Add(10 * time.Second))
	src.remove(20)
	m.sample(t0.Add(20 * time.Second))
	m.evaluate(t0.Add(20 * time.Second))
	if m.groups["Quiet"] == nil {
		t.Fatal("group with recent writes must be kept")
	}
	later := t0.Add(25 * time.Hour)
	m.sample(later)
	m.evaluate(later)
	if m.groups["Quiet"] != nil {
		t.Fatal("idle group should be pruned")
	}
}

func TestWindowSlides(t *testing.T) {
	w := newWindow(60, 60)
	w.add(0, 5)
	w.add(59*60, 7)
	if w.total(59*60) != 12 {
		t.Fatal("both buckets inside window")
	}
	if w.total(60*60) != 7 {
		t.Fatalf("oldest bucket should expire, got %d", w.total(60*60))
	}
	if w.total(10_000_000) != 0 {
		t.Fatal("long gap clears window")
	}
}

func TestGroupName(t *testing.T) {
	cases := []struct {
		path string
		args []string
		want string
	}{
		{"/Applications/Antigravity.app/Contents/Frameworks/Antigravity Helper (Renderer).app/Contents/MacOS/Antigravity Helper (Renderer)", nil, "Antigravity"},
		{"/Users/x/.local/share/claude/versions/2.1.3", []string{"claude", "--resume"}, "claude"},
		{"/opt/homebrew/bin/node", []string{"node", "--max-old-space-size=4096", "/opt/homebrew/bin/codex", "exec"}, "node codex"},
		{`C:\Program Files\App\app.exe`, nil, "app.exe"},
		{"/bin/zsh", []string{"-zsh"}, "zsh"},
		{`C:\Program Files\nodejs\node.exe`, nil, "node.exe"},
		{`C:\Program Files\nodejs\node.exe`, []string{`C:\Program Files\nodejs\node.exe`}, "node.exe"},
		{`C:\jdk\bin\java.exe`, []string{`C:\jdk\bin\java.exe`, "-cp", "lib/*", "com.example.Server"}, "java.exe com.example.Server"},
		{"/usr/bin/java", []string{"java", "-jar", "/opt/build/tool.jar"}, "java tool.jar"},
		{`C:\deno\deno.exe`, []string{"deno", "run", `C:\Alpha\main.ts`}, "deno.exe main.ts"},
		{"/Library/Frameworks/Python.framework/Versions/3.12/Resources/Python.app/Contents/MacOS/Python", []string{"python3.12", "/srv/a/job.py"}, "Python job.py"},
	}
	for _, c := range cases {
		if _, got, _ := groupIdentity(c.path, c.args); got != c.want {
			t.Errorf("groupIdentity(%q, %q) name = %q, want %q", c.path, c.args, got, c.want)
		}
	}
}

// scopedKey mirrors what the platform layers do with perProcess.
func scopedKey(path string, args []string, pid int32) string {
	key, _, perProcess := groupIdentity(path, args)
	if perProcess {
		key = processScopedKey(key, pid, 1)
	}
	return key
}

func TestInterpreterKeysKeepUnrelatedProgramsApart(t *testing.T) {
	pyApp := "/Library/Frameworks/Python.framework/Versions/3.12/Resources/Python.app/Contents/MacOS/Python"
	pairs := []struct {
		label        string
		path         string
		argsA, argsB []string
	}{
		{"framework python scripts", pyApp, []string{"python3", "/srv/a/job.py"}, []string{"python3", "/srv/b/job.py"}},
		{"same relative script", "/usr/bin/node", []string{"node", "index.js"}, []string{"node", "index.js"}},
		{"deno subcommand", "/usr/bin/deno", []string{"deno", "run", "/a/main.ts"}, []string{"deno", "run", "/b/main.ts"}},
		{"dotnet exec", "/usr/bin/dotnet", []string{"dotnet", "exec", "/a/App.dll"}, []string{"dotnet", "exec", "/b/App.dll"}},
		{"java classpath", "/usr/bin/java", []string{"java", "-cp", "/a/lib", "Main"}, []string{"java", "-cp", "/b/lib", "Main"}},
		{"renamed node (process.title)", "/usr/bin/node", []string{"api-server"}, []string{"worker-queue"}},
		{"renamed node keeping argv slots", "/usr/bin/node", []string{"api-server", ""}, []string{"api-server", ""}},
		{"inline code", "/usr/bin/python3", []string{"python3", "-c", "print(1)"}, []string{"python3", "-c", "print(1)"}},
		{"windows relative script", `C:\node\node.exe`, []string{"node", "index.js"}, []string{"node", "index.js"}},
		{"absolute loader, relative script", "/usr/bin/node", []string{"node", "--experimental-loader", "/shared/loader.mjs", "index.js"}, []string{"node", "--experimental-loader", "/shared/loader.mjs", "index.js"}},
		{"unknown flag before absolute path", "/usr/bin/node", []string{"node", "--some-new-flag", "/shared/x.mjs", "index.js"}, []string{"node", "--some-new-flag", "/shared/x.mjs", "index.js"}},
		{"free-threaded python", `C:\Python313\python3.13t.exe`, []string{"python3.13t", `C:\Alpha\a.py`}, []string{"python3.13t", `C:\Beta\b.py`}},
		{"xcode python", "/Applications/Xcode.app/Contents/Developer/Library/Frameworks/Python3.framework/Versions/3.9/Resources/Python.app/Contents/MacOS/Python", []string{"python3", "/srv/a/job.py"}, []string{"python3", "/srv/b/job.py"}},
		{"python inline code with absolute arg", "/usr/bin/python3", []string{"python3", "-c", "import alpha; alpha.run()", "/shared/cache"}, []string{"python3", "-c", "import beta; beta.run()", "/shared/cache"}},
		{"python clustered inline", "/usr/bin/python3", []string{"python3", "-uc", "import alpha", "/shared/cache"}, []string{"python3", "-uc", "import alpha", "/shared/cache"}},
		{"ruby -I dir then relative script", "/usr/bin/ruby", []string{"ruby", "-I", "/shared/lib", "job.rb"}, []string{"ruby", "-I", "/shared/lib", "job.rb"}},
		{"bash -c with absolute arg", "/bin/bash", []string{"bash", "-c", "echo hi", "/tmp/x"}, []string{"bash", "-c", "echo hi", "/tmp/x"}},
		{"bash reads program from stdin", "/bin/bash", []string{"bash", "-s", "/shared/cache"}, []string{"bash", "-s", "/shared/cache"}},
		{"bash clustered stdin", "/bin/bash", []string{"bash", "-es", "/shared/cache"}, []string{"bash", "-es", "/shared/cache"}},
		{"python /dev/stdin", "/usr/bin/python3", []string{"python3", "/dev/stdin"}, []string{"python3", "/dev/stdin"}},
		{"process substitution", "/bin/bash", []string{"bash", "/dev/fd/63"}, []string{"bash", "/dev/fd/63"}},
		{"windows pipe path", `C:\node\node.exe`, []string{"node", `\\.\pipe\x`}, []string{"node", `\\.\pipe\x`}},
		{"windows rooted script", `C:\node\node.exe`, []string{"node", "/app/main.js"}, []string{"node", "/app/main.js"}},
		{"cmd batch jobs", `C:\Windows\System32\cmd.exe`, []string{"cmd", "/c", `C:\Alpha\job.cmd`}, []string{"cmd", "/c", `C:\Beta\job.cmd`}},
		{"cmd built-in command", `C:\Windows\System32\cmd.exe`, []string{"cmd", "/c", "copy", "a", "b"}, []string{"cmd", "/c", "copy", "a", "b"}},
		{"unknown host, different targets", `C:\Tools\runner.exe`, []string{"runner", `C:\Alpha\job.xml`}, []string{"runner", `C:\Beta\job.xml`}},
		{"unknown host, relative target", "/opt/bin/runner", []string{"runner", "job.xml"}, []string{"runner", "job.xml"}},
		{"unknown host, unknown flag before target", "/opt/bin/runner", []string{"runner", "--config", "/etc/a.conf"}, []string{"runner", "--config", "/etc/a.conf"}},
		{"python debug build", `C:\Python313\python_d.exe`, []string{"python_d", `C:\Alpha\a.py`}, []string{"python_d", `C:\Beta\b.py`}},
		{"python debug build inline", `C:\Python313\python_d.exe`, []string{"python_d", "-c", "x"}, []string{"python_d", "-c", "x"}},
		{"electron runtime, two projects", `C:\tools\electron\electron.exe`, []string{"electron", `C:\projects\alpha`}, []string{"electron", `C:\projects\beta`}},
		{"electron runtime, current folder", "/usr/local/lib/node_modules/electron/dist/Electron.app/Contents/MacOS/Electron", []string{"Electron", "."}, []string{"Electron", "."}},
		{"electron runtime helpers", "/usr/local/lib/node_modules/electron/dist/Electron.app/Contents/Frameworks/Electron Helper (Renderer).app/Contents/MacOS/Electron Helper (Renderer)", []string{"Electron Helper (Renderer)", "--type=renderer"}, []string{"Electron Helper (Renderer)", "--type=renderer"}},
		{"windows powershell positional command", `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, []string{"powershell", `C:\a.ps1`}, []string{"powershell", `C:\a.ps1`}},
	}
	for _, p := range pairs {
		if a, b := scopedKey(p.path, p.argsA, 1), scopedKey(p.path, p.argsB, 2); a == b {
			t.Errorf("%s: unrelated programs share key %q", p.label, a)
		}
	}
}

func TestSameAbsoluteScriptMerges(t *testing.T) {
	worker := []string{`C:\node\node.exe`, `C:\app\server.js`}
	if a, b := scopedKey(`C:\node\node.exe`, worker, 1), scopedKey(`C:\node\node.exe`, worker, 2); a != b {
		t.Error("cluster workers of one app must add up")
	}
	inspectA := []string{"node", "--inspect-port=9230", "/srv/app/server.js"}
	inspectB := []string{"node", "--inspect-port=9231", "/srv/app/server.js"}
	if a, b := scopedKey("/usr/bin/node", inspectA, 1), scopedKey("/usr/bin/node", inspectB, 2); a != b {
		t.Error("workers differing only in interpreter options must add up")
	}
	jvm := []string{"java", "-Xmx4g", "-Dmode=prod", "-jar", "/opt/app.jar"}
	if a, b := scopedKey("/usr/bin/java", jvm, 1), scopedKey("/usr/bin/java", jvm, 2); a != b {
		t.Error("JVM options must not make a jar launch ambiguous")
	}
	file := []string{"pwsh", "-NoProfile", "-File", `C:\tools\job.ps1`}
	if a, b := scopedKey(`C:\pwsh\pwsh.exe`, file, 1), scopedKey(`C:\pwsh\pwsh.exe`, file, 2); a != b {
		t.Error("pwsh -File with a full path must add up")
	}
	sh := []string{"bash", "-eu", "/opt/backup.sh"}
	if a, b := scopedKey("/bin/bash", sh, 1), scopedKey("/bin/bash", sh, 2); a != b {
		t.Error("clustered switches before an absolute script must add up")
	}
	exe := `C:\Users\me\AppData\Local\Programs\Antigravity\Antigravity.exe`
	renderer := []string{exe, "--type=renderer", "--lang=en-US", "/prefetch:1"}
	gpu := []string{exe, "--type=gpu-process", "/prefetch:2"}
	if a, b := scopedKey(exe, renderer, 1), scopedKey(exe, gpu, 2); a != b || a != scopedKey(exe, []string{exe}, 3) {
		t.Error("an app's main process and helpers (switches only) must add up")
	}
	job := []string{"cmd", "/c", `C:\backup\nightly.cmd`}
	if a, b := scopedKey(`C:\Windows\System32\cmd.exe`, job, 1), scopedKey(`C:\Windows\System32\cmd.exe`, job, 2); a != b {
		t.Error("repeated runs of one batch file must add up")
	}
	if a, b := scopedKey("/usr/local/bin/claude", []string{"claude", "--resume"}, 1), scopedKey("/usr/local/bin/claude", []string{"claude"}, 2); a != b {
		t.Error("a CLI app run with switches only stays one app")
	}
	run := []string{"node", "/srv/app/server.js"}
	if a, b := scopedKey("/usr/bin/node", run, 1), scopedKey("/usr/bin/node", run, 2); a != b {
		t.Error("repeated short-lived runs of one script must add up")
	}
}

func TestFormatBytes(t *testing.T) {
	if got := formatBytes(gb(1000)); got != "1.0 TB" {
		t.Fatal(got)
	}
	if got := formatBytes(999); got != "999 B" {
		t.Fatal(got)
	}
}

func TestAutoQuitIgnoresOpenOrSnoozedWarningButNotMute(t *testing.T) {
	m, src := newTestMonitor()
	m.cfg.AutoQuitProcessHourLimitGB = 30
	src.set(10, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(15))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	warn := m.evaluate(now)
	if len(warn) != 1 || warn[0].AutoQuit {
		t.Fatalf("want a plain warning first, got %+v", warn)
	}
	m.setPrompting(warn[0], true)
	m.snooze(warn[0], now.Add(time.Hour))
	m.setPrompting(warn[0], true)
	src.set(10, 1, gb(35))
	now = now.Add(10 * time.Second)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 1 || !got[0].AutoQuit {
		t.Fatalf("auto-quit must fire while the warning is open and snoozed, got %+v", got)
	}
	if got := m.evaluate(now.Add(10 * time.Second)); len(got) != 0 {
		t.Fatalf("a process auto-quit was tried on must not be retried every sample, got %+v", got)
	}
	m.mute(warn[0], now.Add(24*time.Hour))
	src.set(11, 1, gb(40))
	now = now.Add(10 * time.Second)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 0 {
		t.Fatalf("muted app must not be auto-quit, got %+v", got)
	}
}

func TestAutoQuitOnlyTerminatesHeavyProcesses(t *testing.T) {
	m, src := newTestMonitor()
	m.cfg.AutoQuitProcessHourLimitGB = 30
	src.set(10, 1, 0)
	src.set(11, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(25)) // same group, each under the per-process limit
	src.set(11, 1, gb(25))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	for _, a := range m.evaluate(now) {
		if a.AutoQuit {
			t.Fatalf("no single process crossed the limit, nothing may be auto-quit: %+v", a)
		}
	}
	src.set(11, 1, gb(31))
	now = now.Add(10 * time.Second)
	m.sample(now)
	got := m.evaluate(now)
	if len(got) != 1 || !got[0].AutoQuit || len(got[0].Targets) != 1 || got[0].Targets[0].PID != 11 {
		t.Fatalf("only pid 11 crossed the limit, got %+v", got)
	}
}
func TestDiskAlertIsIndependentOfKnownApps(t *testing.T) {
	m, src := newTestMonitor()
	m.cfg.DiskHourLimitGB = 60
	m.cfg.Ignore = []string{"Runaway"}
	src.set(10, 1, 0)
	src.diskList = []diskCounter{{ID: "a", Written: 0}}
	m.sample(t0)
	src.set(10, 1, gb(80)) // may have gone to an excluded disk
	src.diskList = []diskCounter{{ID: "a", Written: gb(70)}}
	now := t0.Add(10 * time.Second)
	m.sample(now)
	got := m.evaluate(now)
	if len(got) != 1 || got[0].Kind != alertDisk {
		t.Fatalf("70 GB on the watched disks is over the limit, want a disk alert, got %+v", got)
	}
}

func TestDiskDayRuleWhenHourUnderLimit(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{{ID: "a", Written: 0}}
	m.sample(t0)
	now := t0
	var written uint64
	for h := 0; h < 10; h++ {
		now = now.Add(time.Hour)
		written += gb(25)
		src.diskList = []diskCounter{{ID: "a", Written: written}}
		m.sample(now)
	}
	got := m.evaluate(now)
	if len(got) != 1 || got[0].Kind != alertDisk || got[0].WindowLabel != "the last 24 hours" {
		t.Fatalf("250 GB/day over a 200 GB limit should alert, got %+v", got)
	}
}

func TestSameNameDifferentPathsStayApart(t *testing.T) {
	src := &fakeSource{ids: map[int32]procIdentity{}}
	for pid, script := range map[int32]string{1: `C:\Alpha\index.js`, 2: `C:\Beta\index.js`} {
		key, name, _ := groupIdentity(`C:\node\node.exe`, []string{"node", script})
		src.ids[pid] = procIdentity{Key: key, Group: name}
	}
	m := newMonitor(src, testConfig(), 999)
	src.set(1, 1, 0)
	src.set(2, 1, 0)
	m.sample(t0)
	src.set(1, 1, gb(6))
	src.set(2, 1, gb(6))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	if len(m.groups) != 2 {
		t.Fatalf("want two groups, got %d", len(m.groups))
	}
	if got := m.evaluate(now); len(got) != 0 {
		t.Fatalf("6 GB each must not add up to one 12 GB app, got %+v", got)
	}
}

func TestQuitCountsLaterWritesInSameBucket(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(15))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	m.markStopped(alerts[0], now)
	src.set(10, 1, gb(26)) // survivor keeps writing within the same minute
	now = now.Add(20 * time.Second)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 1 || got[0].Bytes != gb(11) {
		t.Fatalf("writes after the quit in the same bucket must count, got %+v", got)
	}
}
func TestQuitStartsGroupOverAndReportsReplacement(t *testing.T) {
	m, src := newTestMonitor()
	src.set(10, 1, 0)
	m.sample(t0)
	src.set(10, 1, gb(15))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	alerts := m.evaluate(now)
	if len(alerts) != 1 {
		t.Fatalf("want alert, got %+v", alerts)
	}
	m.setPrompting(alerts[0], true)

	// While the dialog is open the old process exits and a replacement starts.
	src.remove(10)
	src.set(11, 5, gb(1))
	now = now.Add(2 * time.Minute)
	m.sample(now)
	targets := m.liveTargets(alerts[0], now)
	if len(targets) != 1 || targets[0].PID != 11 {
		t.Fatalf("quit must act on the live replacement, got %+v", targets)
	}
	m.setPrompting(alerts[0], false)
	m.markStopped(alerts[0], now)
	now = now.Add(2 * time.Minute)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 0 {
		t.Fatalf("history before the quit must not re-alert, got %+v", got)
	}
	src.set(11, 5, gb(13))
	now = now.Add(2 * time.Minute)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 1 {
		t.Fatalf("a survivor that keeps writing must alert again, got %+v", got)
	}
}

func TestWindowTotalAfter(t *testing.T) {
	w := newWindow(60, 60)
	w.add(0, 5)
	w.add(120, 7)
	w.add(240, 11)
	if got := w.totalAfter(240, 120); got != 11 {
		t.Fatalf("only buckets after the since-bucket count, got %d", got)
	}
	if got := w.totalAfter(240, -1_000_000); got != 23 {
		t.Fatalf("since before the window counts everything, got %d", got)
	}
	if got := w.totalAfter(240, 240); got != 0 {
		t.Fatalf("since in the newest bucket counts nothing, got %d", got)
	}
}

func TestIsFullyQualified(t *testing.T) {
	cases := []struct {
		path    string
		windows bool
		want    bool
	}{
		{"/srv/a.js", false, true}, {"a.js", false, false}, {"./a.js", false, false},
		{`C:\app\a.js`, true, true}, {"c:/app/a.js", true, true}, {`\\server\share\a.js`, true, true},
		{"/app/main.js", true, false}, {`\app\main.js`, true, false}, {"C:main.js", true, false}, {`.\a.js`, true, false},
	}
	for _, c := range cases {
		if got := isFullyQualified(c.path, c.windows); got != c.want {
			t.Errorf("isFullyQualified(%q, windows=%v) = %v, want %v", c.path, c.windows, got, c.want)
		}
	}
}

func TestUnidentifiedProcessesNeverMerge(t *testing.T) {
	src := &fakeSource{ids: map[int32]procIdentity{}}
	m := newMonitor(src, testConfig(), 999)
	src.set(1, 1, 0)
	src.set(2, 1, 0)
	m.sample(t0)
	src.set(1, 1, gb(6))
	src.set(2, 1, gb(6))
	now := t0.Add(10 * time.Second)
	m.sample(now)
	if len(m.groups) != 2 {
		t.Fatalf("processes with no identity must stay apart, got %d groups", len(m.groups))
	}
}

func TestNestedAppsAreSeparate(t *testing.T) {
	xcode, _, _ := groupIdentity("/Applications/Xcode.app/Contents/MacOS/Xcode", nil)
	instruments, name, _ := groupIdentity("/Applications/Xcode.app/Contents/Applications/Instruments.app/Contents/MacOS/Instruments", nil)
	if xcode == instruments || name != "Instruments" {
		t.Fatalf("Instruments must be its own app, got key %q name %q", instruments, name)
	}
	helper, _, _ := groupIdentity("/Applications/Xcode.app/Contents/Applications/Instruments.app/Contents/Frameworks/Helper.app/Contents/MacOS/Helper", nil)
	if helper != instruments {
		t.Fatalf("Instruments' own helpers still fold into Instruments, got %q", helper)
	}
	codeHelper, _, _ := groupIdentity("/Applications/Code.app/Contents/Frameworks/Code Helper.app/Contents/MacOS/Code Helper", nil)
	code, _, _ := groupIdentity("/Applications/Code.app/Contents/MacOS/Electron", []string{"/Applications/Code.app/Contents/MacOS/Electron"})
	if codeHelper != code {
		t.Fatalf("framework helpers fold into their app: %q vs %q", codeHelper, code)
	}
}

func TestFailedFirstSnapshotDoesNotCountHistory(t *testing.T) {
	m, src := newTestMonitor()
	m.cfg.AutoQuitProcessHourLimitGB = 100
	src.set(10, 1, gb(120)) // lifetime writes from before the watcher started
	src.fail = true
	m.sample(t0)
	src.fail = false
	now := t0.Add(10 * time.Second)
	m.sample(now)
	now = now.Add(10 * time.Second)
	m.sample(now)
	if got := m.evaluate(now); len(got) != 0 {
		t.Fatalf("history must not count after a failed first snapshot, got %+v", got)
	}
}

func TestRepeatingProblemIsLoggedOncePerHour(t *testing.T) {
	l := &eventLog{path: filepath.Join(t.TempDir(), "events.log"), lastLimited: map[string]time.Time{}}
	for range 360 { // an hour of 10-second samples all failing the same way
		l.writeLimited("snapshot failed", "sampling processes failed: %v", "snapshot failed")
	}
	l.writeLimited("other", "sampling processes failed: %v", "other")
	data, err := os.ReadFile(l.path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 2 {
		t.Fatalf("want 2 log lines, got %d:\n%s", lines, data)
	}
}
