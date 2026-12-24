package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

type procCounter struct {
	PID     int32
	Start   uint64 // OS-specific start stamp; with PID it identifies one process
	Written uint64 // bytes written since the process started
}

type diskCounter struct {
	ID      string
	Written uint64 // bytes written since the disk appeared
	Name    string // for people, e.g. "Internal SSD · APPLE SSD AP1024Z"
}

type procIdentity struct {
	Key     string // what decides group membership
	Group   string // display name
	Path    string
	Cmdline string
}

type source interface {
	processes(dst []procCounter) ([]procCounter, error)
	disks(dst []diskCounter, includeExternal bool) ([]diskCounter, error)
	// swapWritten is the bytes the OS has written to its swap since boot;
	// ok is false where it can't be read.
	swapWritten() (uint64, bool)
	identify(pid int32, start uint64) (procIdentity, bool)
}

type procState struct {
	start    uint64
	written  uint64
	seen     uint32
	group    *groupState
	identity procIdentity
	recent   window
	autoQuit bool // auto-quit already tried; don't retry every sample if it failed
}

type groupState struct {
	key         string
	name        string
	hour        window
	day         window
	lastBytes   uint64
	live        int
	snoozeUntil time.Time
	mutedUntil  time.Time
	actedAt     time.Time // when processes were last terminated; earlier writes no longer trigger alerts
	actedHour   uint64    // hour-window bucket value at actedAt
	actedDay    uint64    // day-window bucket value at actedAt
	prompting   bool
}

type diskState struct {
	written uint64
	seen    uint32
	present bool
	name    string
	hour    window
	day     window
}

type swapState struct {
	written uint64
	known   bool
	hour    window
	day     window
}

// swapGroupName is how swap appears among the apps in a disk warning.
const swapGroupName = "Memory swap (macOS)"

type monitor struct {
	src     source
	cfg     config
	selfPID int32

	procs  map[int32]*procState
	groups map[string]*groupState
	disk   *groupState
	disks  map[string]*diskState
	swap   swapState

	gen          uint32
	primed       bool
	diskOK       bool
	last         time.Time
	lastInterval float64

	procBuf []procCounter
	diskBuf []diskCounter
}

const diskGroupName = "All disks"

func newMonitor(src source, cfg config, selfPID int32) *monitor {
	return &monitor{
		src:     src,
		cfg:     cfg,
		selfPID: selfPID,
		procs:   make(map[int32]*procState, 512),
		groups:  make(map[string]*groupState, 32),
		disk:    newGroup(diskGroupName, diskGroupName),
		disks:   make(map[string]*diskState, 4),
		swap:    swapState{hour: newWindow(60, 60), day: newWindow(24, 3600)},
		procBuf: make([]procCounter, 0, 1024),
		diskBuf: make([]diskCounter, 0, 8),
	}
}

func newGroup(key, name string) *groupState {
	return &groupState{key: key, name: name, hour: newWindow(60, 60), day: newWindow(24, 3600)}
}

func (g *groupState) ignoredBy(cfg *config) bool {
	return cfg.isIgnored(g.name) || cfg.isIgnored(g.key)
}

func (m *monitor) sample(now time.Time) error {
	m.gen++
	nowUnix := now.Unix()
	if m.primed {
		m.lastInterval = now.Sub(m.last).Seconds()
	}
	m.last = now

	for _, g := range m.groups {
		g.lastBytes = 0
	}
	procErr := m.sampleProcesses(nowUnix)
	m.sampleDisks(nowUnix)
	m.sampleSwap(nowUnix)
	// Priming means "a baseline of every process exists"; a failed snapshot
	// gives none, and the next one must not count lifetime history as new.
	if procErr == nil {
		m.primed = true
	}
	return procErr
}

func (m *monitor) sampleProcesses(nowUnix int64) error {
	procs, err := m.src.processes(m.procBuf[:0])
	m.procBuf = procs[:0]
	if err != nil {
		return err
	}
	for _, p := range procs {
		if p.PID == m.selfPID {
			continue
		}
		st := m.procs[p.PID]
		if st != nil && st.start != p.Start {
			m.dropProc(p.PID, st)
			st = nil
		}
		var delta uint64
		switch {
		case st == nil:
			st = &procState{start: p.Start}
			m.procs[p.PID] = st
			// Before priming every process is pre-existing history; after it,
			// a new process started since the last sample, so all its writes are new.
			if m.primed {
				delta = p.Written
			}
		case p.Written >= st.written:
			delta = p.Written - st.written
		}
		st.written = p.Written
		st.seen = m.gen
		if delta == 0 {
			continue
		}
		if st.group == nil {
			m.attachGroup(p, st)
		}
		st.recent.add(nowUnix, delta)
		g := st.group
		g.hour.add(nowUnix, delta)
		g.day.add(nowUnix, delta)
		g.lastBytes += delta
	}
	for pid, st := range m.procs {
		if st.seen != m.gen {
			m.dropProc(pid, st)
		}
	}
	return nil
}

func (m *monitor) attachGroup(p procCounter, st *procState) {
	id, ok := m.src.identify(p.PID, p.Start)
	if !ok || id.Group == "" {
		id.Group = fmt.Sprintf("pid %d", p.PID)
		id.Key = processScopedKey(id.Group, p.PID, p.Start)
	}
	if id.Key == "" {
		id.Key = id.Group
	}
	st.identity = id
	g := m.groups[id.Key]
	if g == nil {
		g = newGroup(id.Key, id.Group)
		m.groups[id.Key] = g
	}
	g.live++
	st.group = g
	st.recent = newWindow(12, 300)
}

func (m *monitor) dropProc(pid int32, st *procState) {
	if st.group != nil {
		st.group.live--
	}
	delete(m.procs, pid)
}

func (m *monitor) sampleSwap(nowUnix int64) {
	written, ok := m.src.swapWritten()
	if !ok {
		return
	}
	if m.swap.known && written > m.swap.written {
		m.swap.hour.add(nowUnix, written-m.swap.written)
		m.swap.day.add(nowUnix, written-m.swap.written)
	}
	m.swap.written, m.swap.known = written, true
}

func (m *monitor) sampleDisks(nowUnix int64) {
	disks, err := m.src.disks(m.diskBuf[:0], m.cfg.IncludeExternalDisk)
	m.diskBuf = disks[:0]
	m.disk.lastBytes = 0
	if err != nil {
		m.diskOK = false
		return
	}
	m.diskOK = true
	var delta uint64
	for _, d := range disks {
		st := m.disks[d.ID]
		if st != nil && d.Name != "" && st.name != "" && d.Name != st.name {
			// Another drive under a reused ID: keep the old one's history
			// under its own key so its writes aren't given to this one.
			m.disks[fmt.Sprintf("%s\x00gone%d", d.ID, m.gen)] = st
			st = nil
		}
		switch {
		case st == nil:
			// A disk that appears after priming is baselined, not counted: its
			// counter holds writes from before we could see it.
			st = &diskState{hour: newWindow(60, 60), day: newWindow(24, 3600)}
			m.disks[d.ID] = st
		case st.present && d.Written >= st.written:
			if dd := d.Written - st.written; dd > 0 {
				st.hour.add(nowUnix, dd)
				st.day.add(nowUnix, dd)
				delta += dd
			}
		}
		st.written, st.seen, st.present = d.Written, m.gen, true
		if d.Name != "" {
			st.name = d.Name
		}
	}
	// A disk that went away keeps its share of the day so warnings can still
	// name it; if it comes back it is baselined again.
	for id, st := range m.disks {
		if st.seen != m.gen {
			st.present = false
			if st.day.total(nowUnix) == 0 {
				delete(m.disks, id)
			}
		}
	}
	if delta > 0 {
		m.disk.hour.add(nowUnix, delta)
		m.disk.day.add(nowUnix, delta)
		m.disk.lastBytes = delta
	}
}

type alertKind int

const (
	alertApp alertKind = iota
	alertDisk
)

type target struct {
	PID     int32
	Start   uint64
	Name    string
	Path    string
	Cmdline string
	Bytes   uint64 // written in the last hour
}

type groupTotal struct {
	Name  string
	Bytes uint64
}

type alert struct {
	Kind        alertKind
	GroupKey    string
	Group       string
	WindowLabel string
	Bytes       uint64
	Limit       uint64
	Rate        float64 // bytes per second in the latest sample
	Targets     []target
	Top         []groupTotal
	Disks       []groupTotal // where a disk alert's writes went
	AutoQuit    bool
	Test        bool // from `ssdwatch test-alert`
}

func (m *monitor) currentRate(g *groupState) float64 {
	if m.lastInterval <= 0 {
		return 0
	}
	return float64(g.lastBytes) / m.lastInterval
}

func (m *monitor) evaluate(now time.Time) []alert {
	nowUnix := now.Unix()
	var alerts []alert
	autoLimit := gb(m.cfg.AutoQuitProcessHourLimitGB)
	hourLimit := gb(m.cfg.AppHourLimitGB)
	dayLimit := gb(m.cfg.AppDayLimitGB)
	for _, g := range m.groups {
		if g.ignoredBy(&m.cfg) {
			continue
		}
		hour, day := g.hour.total(nowUnix), g.day.total(nowUnix)
		if !g.actedAt.IsZero() {
			hour = g.hour.totalSince(nowUnix, g.actedAt.Unix(), g.actedHour)
			day = g.day.totalSince(nowUnix, g.actedAt.Unix(), g.actedDay)
		}
		// Auto-quit is a safety net, so an open or snoozed warning must not
		// hold it back; only mute and ignore do.
		if autoLimit > 0 && !now.Before(g.mutedUntil) {
			if heavy := m.autoQuitTargets(g, nowUnix, autoLimit); len(heavy) > 0 {
				alerts = append(alerts, alert{Kind: alertApp, GroupKey: g.key, Group: g.name, WindowLabel: "the last hour",
					Bytes: heavy[0].Bytes, Limit: autoLimit, Rate: m.currentRate(g), Targets: heavy, AutoQuit: true})
				continue
			}
		}
		if g.prompting || now.Before(g.snoozeUntil) {
			continue
		}
		var a alert
		switch {
		case hourLimit > 0 && hour >= hourLimit:
			a = alert{WindowLabel: "the last hour", Bytes: hour, Limit: hourLimit}
		case dayLimit > 0 && day >= dayLimit:
			a = alert{WindowLabel: "the last 24 hours", Bytes: day, Limit: dayLimit}
		default:
			continue
		}
		a.Kind = alertApp
		a.GroupKey = g.key
		a.Group = g.name
		a.Rate = m.currentRate(g)
		a.Targets = m.targetsFor(g, nowUnix)
		alerts = append(alerts, a)
	}
	if a := m.evaluateDisk(now); a != nil {
		alerts = append(alerts, *a)
	}
	m.prune(now)
	return alerts
}

// evaluateDisk judges physical writes on their own. App counters can't be
// subtracted from them: an app's writes may land on an excluded disk or be pipe traffic.
func (m *monitor) evaluateDisk(now time.Time) *alert {
	g := m.disk
	if !m.diskOK || g.prompting || now.Before(g.snoozeUntil) {
		return nil
	}
	nowUnix := now.Unix()
	hour := g.hour.total(nowUnix)
	day := g.day.total(nowUnix)
	var a *alert
	switch {
	case gb(m.cfg.DiskHourLimitGB) > 0 && hour >= gb(m.cfg.DiskHourLimitGB):
		a = &alert{WindowLabel: "the last hour", Bytes: hour, Limit: gb(m.cfg.DiskHourLimitGB)}
	case gb(m.cfg.DiskDayLimitGB) > 0 && day >= gb(m.cfg.DiskDayLimitGB):
		a = &alert{WindowLabel: "the last 24 hours", Bytes: day, Limit: gb(m.cfg.DiskDayLimitGB)}
	default:
		return nil
	}
	hourly := a.WindowLabel == "the last hour"
	a.Kind = alertDisk
	a.GroupKey = g.key
	a.Group = g.name
	a.Rate = m.currentRate(g)
	a.Top = m.topGroups(nowUnix, hourly, 5)
	if swap := m.swapTotal(nowUnix, hourly); swap > 0 {
		a.Top = append(a.Top, groupTotal{Name: swapGroupName, Bytes: swap})
		sort.SliceStable(a.Top, func(i, j int) bool { return a.Top[i].Bytes > a.Top[j].Bytes })
		a.Top = a.Top[:min(len(a.Top), 5)]
	}
	a.Disks = m.diskShares(nowUnix, hourly)
	return a
}

func (m *monitor) swapTotal(nowUnix int64, hourly bool) uint64 {
	if hourly {
		return m.swap.hour.total(nowUnix)
	}
	return m.swap.day.total(nowUnix)
}

func (m *monitor) diskShares(nowUnix int64, hourly bool) []groupTotal {
	var shares []groupTotal
	for id, st := range m.disks {
		b := st.day.total(nowUnix)
		if hourly {
			b = st.hour.total(nowUnix)
		}
		if b == 0 {
			continue
		}
		name := st.name
		if name == "" {
			name = "Disk " + id
		}
		shares = append(shares, groupTotal{Name: name, Bytes: b})
	}
	sort.Slice(shares, func(i, j int) bool {
		if shares[i].Bytes != shares[j].Bytes {
			return shares[i].Bytes > shares[j].Bytes
		}
		return shares[i].Name < shares[j].Name
	})
	return shares
}

func (m *monitor) targetsFor(g *groupState, nowUnix int64) []target {
	var targets []target
	for pid, st := range m.procs {
		if st.group != g {
			continue
		}
		recent := st.recent.total(nowUnix)
		if recent == 0 {
			continue
		}
		targets = append(targets, target{
			PID:     pid,
			Start:   st.start,
			Name:    baseName(st.identity.Path),
			Path:    st.identity.Path,
			Cmdline: st.identity.Cmdline,
			Bytes:   recent,
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Bytes > targets[j].Bytes })
	return targets
}

// autoQuitTargets returns processes that by themselves wrote at least limit
// in the last hour, marking each so a failed termination isn't retried.
func (m *monitor) autoQuitTargets(g *groupState, nowUnix int64, limit uint64) []target {
	var heavy []target
	for _, t := range m.targetsFor(g, nowUnix) {
		st := m.procs[t.PID]
		if t.Bytes < limit || st == nil || st.autoQuit {
			continue
		}
		st.autoQuit = true
		heavy = append(heavy, t)
	}
	return heavy
}

func (m *monitor) topGroups(nowUnix int64, hourly bool, n int) []groupTotal {
	var totals []groupTotal
	for _, g := range m.groups {
		var b uint64
		if hourly {
			b = g.hour.total(nowUnix)
		} else {
			b = g.day.total(nowUnix)
		}
		if b > 0 {
			totals = append(totals, groupTotal{Name: g.name, Bytes: b})
		}
	}
	sort.Slice(totals, func(i, j int) bool { return totals[i].Bytes > totals[j].Bytes })
	if len(totals) > n {
		totals = totals[:n]
	}
	return totals
}

func (m *monitor) prune(now time.Time) {
	nowUnix := now.Unix()
	for name, g := range m.groups {
		if g.live == 0 && !g.prompting && !now.Before(g.snoozeUntil) && !now.Before(g.mutedUntil) && g.day.total(nowUnix) == 0 {
			delete(m.groups, name)
		}
	}
}

func (m *monitor) groupFor(a alert) *groupState {
	if a.Kind == alertDisk {
		return m.disk
	}
	return m.groups[a.GroupKey]
}

func (m *monitor) setPrompting(a alert, on bool) {
	if g := m.groupFor(a); g != nil {
		g.prompting = on
	}
}

func (m *monitor) snooze(a alert, until time.Time) {
	if g := m.groupFor(a); g != nil {
		g.prompting = false
		g.snoozeUntil = until
	}
}

func (m *monitor) mute(a alert, until time.Time) {
	if g := m.groupFor(a); g != nil {
		g.prompting = false
		g.snoozeUntil = until
		g.mutedUntil = until
	}
}

// markStopped makes the group start over: only writes after now can alert
// again, so a replacement that keeps writing is reported, not hidden.
func (m *monitor) markStopped(a alert, now time.Time) {
	if g := m.groupFor(a); g != nil {
		nowUnix := now.Unix()
		g.snoozeUntil = time.Time{}
		g.actedAt = now
		g.actedHour, _ = g.hour.bucketAt(nowUnix, nowUnix)
		g.actedDay, _ = g.day.bucketAt(nowUnix, nowUnix)
	}
}

// liveTargets re-reads the group's current writers, so a dialog answered
// minutes later acts on the processes running now.
func (m *monitor) liveTargets(a alert, now time.Time) []target {
	g := m.groupFor(a)
	if g == nil || a.Kind != alertApp {
		return nil
	}
	return m.targetsFor(g, now.Unix())
}

func (a alert) title() string {
	if a.Test {
		return "SSD Write Watcher (test)"
	}
	if a.AutoQuit {
		return "SSD Write Watcher stopped " + a.Group
	}
	if a.Kind == alertDisk {
		return "SSD Write Watcher: heavy disk writes"
	}
	return "SSD Write Watcher: " + a.Group + " is writing a lot"
}

func (a alert) summary() string {
	if a.Kind == alertDisk {
		return fmt.Sprintf("%s written to disk in %s%s.", formatBytes(a.Bytes), a.WindowLabel, diskSplit(a.Disks))
	}
	return fmt.Sprintf("%s wrote %s in %s.", a.Group, formatBytes(a.Bytes), a.WindowLabel)
}

// diskSplit is the per-disk breakdown for the warning history.
func diskSplit(disks []groupTotal) string {
	if len(disks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(disks))
	for _, d := range disks {
		parts = append(parts, d.Name+" "+formatBytes(d.Bytes))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func (a alert) message() string {
	var b strings.Builder
	switch {
	case a.Kind == alertDisk:
		fmt.Fprintf(&b, "Your disks took %s of writes in %s (your limit: %s).\n", formatBytes(a.Bytes), a.WindowLabel, formatBytes(a.Limit))
	case a.AutoQuit:
		fmt.Fprintf(&b, "A %s process wrote %s to disk in %s, over your auto-quit limit of %s per process.\n", a.Group, formatBytes(a.Bytes), a.WindowLabel, formatBytes(a.Limit))
	default:
		fmt.Fprintf(&b, "%s wrote %s to disk in %s (your limit: %s).\n", a.Group, formatBytes(a.Bytes), a.WindowLabel, formatBytes(a.Limit))
	}
	if a.Rate > 0 {
		fmt.Fprintf(&b, "Writing now at %s, about %s per day if it keeps going.\n", formatRate(a.Rate), formatBytes(uint64(a.Rate*86400)))
	}
	if a.Kind == alertApp {
		if len(a.Targets) > 0 {
			b.WriteString("\nProcesses writing the most (last hour):\n")
			for i, t := range a.Targets {
				if i == 5 {
					fmt.Fprintf(&b, "…and %d more\n", len(a.Targets)-5)
					break
				}
				fmt.Fprintf(&b, "• %s (pid %d): %s\n", t.Name, t.PID, formatBytes(t.Bytes))
				detail := t.Cmdline
				if detail == "" {
					detail = t.Path
				}
				if detail != "" {
					fmt.Fprintf(&b, "   %s\n", truncate(detail, 140))
				}
			}
		} else {
			b.WriteString("\nThe processes responsible have already exited.\n")
		}
		if a.AutoQuit {
			b.WriteString("\nThese processes were terminated automatically (autoQuitProcessHourLimitGB).\n")
		}
	} else {
		if len(a.Disks) > 0 {
			fmt.Fprintf(&b, "\nWhere the writes went (%s):\n", a.WindowLabel)
			for _, d := range a.Disks {
				fmt.Fprintf(&b, "• %s: %s\n", d.Name, formatBytes(d.Bytes))
			}
		}
		if len(a.Top) > 0 {
			fmt.Fprintf(&b, "\nApps writing the most (%s):\n", a.WindowLabel)
			for _, t := range a.Top {
				fmt.Fprintf(&b, "• %s: %s\n", t.Name, formatBytes(t.Bytes))
			}
		}
		b.WriteString("\nIf these don't add up, the writer is a system process or one this tool can't see. Run `ssdwatch top --sort total` to look closer.\n")
	}
	return b.String()
}
