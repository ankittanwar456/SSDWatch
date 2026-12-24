package main

import (
	"strings"
	"testing"
	"time"
)

func TestDiskAlertNamesEachDiskAndSwap(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{
		{ID: "int", Written: gb(100), Name: "Internal SSD · Example 512"},
		{ID: "ext", Written: gb(100), Name: "External SSD · Example Portable"},
	}
	src.swap = gb(1)
	m.sample(t0)
	now := t0.Add(10 * time.Second)
	src.diskList[0].Written += gb(50)
	src.diskList[1].Written += gb(20)
	src.swap += gb(30)
	m.sample(now)

	alerts := m.evaluate(now)
	if len(alerts) != 1 || alerts[0].Kind != alertDisk {
		t.Fatalf("want one disk alert, got %+v", alerts)
	}
	a := alerts[0]
	want := []groupTotal{{"Internal SSD · Example 512", gb(50)}, {"External SSD · Example Portable", gb(20)}}
	if len(a.Disks) != 2 || a.Disks[0] != want[0] || a.Disks[1] != want[1] {
		t.Fatalf("per-disk split wrong: %+v", a.Disks)
	}
	if len(a.Top) == 0 || a.Top[0] != (groupTotal{swapGroupName, gb(30)}) {
		t.Fatalf("swap should lead the writers, got %+v", a.Top)
	}
	if s := a.summary(); !strings.Contains(s, "Internal SSD · Example 512 50.0 GB") {
		t.Fatalf("history line should carry the split: %s", s)
	}

	v := newAlertView(a, false)
	if v.Headline != "Heavy writes to your disks" {
		t.Fatalf("71/29 split must not single out a disk: %q", v.Headline)
	}
	if len(v.Lists) != 2 || !strings.HasPrefix(v.Lists[0].Title, "Where the writes went") || v.Lists[0].Processes || !v.Lists[1].Processes {
		t.Fatalf("want disks then apps, got %+v", v.Lists)
	}
}

func TestUnpluggedDiskKeepsItsShare(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{{ID: "a", Written: 0, Name: "Internal SSD"}, {ID: "usb", Written: 0, Name: "External SSD"}}
	m.sample(t0)
	src.diskList = []diskCounter{{ID: "a", Written: gb(1), Name: "Internal SSD"}, {ID: "usb", Written: gb(5), Name: "External SSD"}}
	m.sample(t0.Add(10 * time.Second))
	src.diskList = src.diskList[:1]
	now := t0.Add(20 * time.Second)
	m.sample(now)
	shares := m.diskShares(now.Unix(), true)
	if len(shares) != 2 || shares[0] != (groupTotal{"External SSD", gb(5)}) {
		t.Fatalf("unplugged disk should still be named, got %+v", shares)
	}
	// Plugged back with a counter that moved while away: baselined, not counted.
	src.diskList = append(src.diskList, diskCounter{ID: "usb", Written: gb(900), Name: "External SSD"})
	now = now.Add(10 * time.Second)
	m.sample(now)
	if got := m.disks["usb"].hour.total(now.Unix()); got != gb(5) {
		t.Fatalf("writes made elsewhere must not count, got %s", formatBytes(got))
	}
}

func TestDiskHeadline(t *testing.T) {
	cases := []struct {
		disks []groupTotal
		want  string
	}{
		{nil, "Heavy writes to your disks"},
		{[]groupTotal{{"Internal SSD · APPLE SSD AP1024Z", 9}, {"External SSD · Samsung PSSD T7", 1}}, "Heavy writes to your internal SSD (APPLE SSD AP1024Z)"},
		{[]groupTotal{{"External disk", 5}}, "Heavy writes to your external disk"},
		{[]groupTotal{{"Internal SSD", 6}, {"External SSD", 4}}, "Heavy writes to your disks"},
	}
	for _, c := range cases {
		if got := diskHeadline(c.disks); got != c.want {
			t.Errorf("diskHeadline(%v) = %q, want %q", c.disks, got, c.want)
		}
	}
}

func TestDiskLabel(t *testing.T) {
	if got := diskLabel(true, "SSD", " Samsung PSSD T7 "); got != "External SSD · Samsung PSSD T7" {
		t.Fatal(got)
	}
	if got := diskLabel(false, "", ""); got != "Internal disk" {
		t.Fatal(got)
	}
}

func TestAppAlertView(t *testing.T) {
	targets := make([]target, 7)
	for i := range targets {
		targets[i] = target{PID: int32(100 + i), Name: "Helper", Path: "/bin/helper", Bytes: gb(float64(7 - i))}
	}
	a := alert{Kind: alertApp, Group: "Runaway", WindowLabel: "the last hour", Bytes: gb(30), Limit: gb(20), Rate: 1e9, Targets: targets}
	v := newAlertView(a, true)
	if v.Headline != "Runaway is writing a lot to your disk" || v.LimitText != "150% of your 20.0 GB limit per hour" {
		t.Fatalf("headline/limit: %q / %q", v.Headline, v.LimitText)
	}
	l := v.Lists[0]
	if len(l.Rows) != maxAlertRows || l.Note != "…and 2 more." || l.Rows[0].Fraction != 1 || l.Rows[0].Detail != "pid 100  /bin/helper" {
		t.Fatalf("process list: %+v", l)
	}
	if len(v.Facts) != 2 || !strings.Contains(v.Facts[1].Text, "in about 7 days") {
		t.Fatalf("1 GB/s should wear 600 TB in about a week: %+v", v.Facts)
	}
}

func TestWearText(t *testing.T) {
	cases := map[float64]string{
		1e15:   "in less than a day",
		1.6e12: "in about 12 months",
		1e11:   "in about 16 years",
		1e10:   "",
	}
	for perDay, want := range cases {
		got := wearText(perDay)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("wearText(%g) = %q, want %q", perDay, got, want)
		}
	}
}

func TestReusedDiskIDKeepsHistoriesApart(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{{ID: "1 D:", Written: 0, Name: "External disk · Drive A"}}
	m.sample(t0)
	src.diskList[0].Written = gb(50)
	m.sample(t0.Add(10 * time.Second))
	src.diskList = nil
	m.sample(t0.Add(20 * time.Second))
	src.diskList = []diskCounter{{ID: "1 D:", Written: gb(3), Name: "External disk · Drive B"}}
	m.sample(t0.Add(30 * time.Second))
	src.diskList[0].Written = gb(4)
	now := t0.Add(40 * time.Second)
	m.sample(now)
	got := m.diskShares(now.Unix(), true)
	want := []groupTotal{{"External disk · Drive A", gb(50)}, {"External disk · Drive B", gb(1)}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDriveSwappedBetweenPollsKeepsHistoriesApart(t *testing.T) {
	m, src := newTestMonitor()
	src.diskList = []diskCounter{{ID: "1 D:", Written: 0, Name: "External disk · Drive A"}}
	m.sample(t0)
	src.diskList[0].Written = gb(50)
	m.sample(t0.Add(10 * time.Second))
	src.diskList = []diskCounter{{ID: "1 D:", Written: gb(2), Name: "External disk · Drive B"}}
	m.sample(t0.Add(20 * time.Second))
	src.diskList[0].Written = gb(3)
	now := t0.Add(30 * time.Second)
	m.sample(now)
	got := m.diskShares(now.Unix(), true)
	want := []groupTotal{{"External disk · Drive A", gb(50)}, {"External disk · Drive B", gb(1)}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
