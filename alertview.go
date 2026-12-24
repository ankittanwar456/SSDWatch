package main

import (
	"fmt"
	"strings"
)

// typicalSSDEndurance is the rated writes (TBW) of a common 1 TB consumer SSD.
const typicalSSDEndurance = 600e12

// alertView is what the macOS warning window shows; it is passed as JSON to
// the short-lived window process.
type alertView struct {
	Title     string      `json:"title"`
	Headline  string      `json:"headline"`
	Amount    string      `json:"amount"`
	Caption   string      `json:"caption"`
	Fraction  float64     `json:"fraction"`
	LimitText string      `json:"limitText"`
	Facts     []alertFact `json:"facts"`
	Lists     []alertList `json:"lists"`
	Note      string      `json:"note"`
	CanQuit   bool        `json:"canQuit"`
	Slot      int         `json:"slot"`
}

type alertFact struct {
	Symbol string `json:"symbol"`
	Text   string `json:"text"`
}

type alertList struct {
	Title string     `json:"title"`
	Rows  []alertRow `json:"rows"`
	Note  string     `json:"note"`
	// Processes shows the Activity Monitor link: it lists processes, not disks.
	Processes bool `json:"processes"`
}

type alertRow struct {
	Name     string  `json:"name"`
	Detail   string  `json:"detail"`
	Amount   string  `json:"amount"`
	Fraction float64 `json:"fraction"`
}

const maxAlertRows = 5

func newAlertView(a alert, canQuit bool) alertView {
	v := alertView{
		Title:    "SSD Write Watcher",
		Amount:   formatBytes(a.Bytes),
		Caption:  "written in " + a.WindowLabel,
		CanQuit:  canQuit,
		Headline: a.Group + " is writing a lot to your disk",
	}
	if a.Test {
		v.Title += " (test)"
	}
	if a.Limit > 0 {
		v.Fraction = float64(a.Bytes) / float64(a.Limit)
		v.LimitText = fmt.Sprintf("%.0f%% of your %s limit %s", v.Fraction*100, formatBytes(a.Limit), limitPeriod(a.WindowLabel))
	}
	if a.Rate > 0 {
		perDay := a.Rate * 86400
		v.Facts = append(v.Facts, alertFact{"speedometer",
			fmt.Sprintf("Writing now at %s, about %s a day if it keeps going.", formatRate(a.Rate), formatBytes(uint64(perDay)))})
		if wear := wearText(perDay); wear != "" {
			v.Facts = append(v.Facts, alertFact{"hourglass", wear})
		}
	} else {
		v.Facts = append(v.Facts, alertFact{"pause.circle", "It is not writing at this moment."})
	}

	if a.Swap > 0 && len(a.Memory) > 0 {
		v.Facts = append(v.Facts, alertFact{"memorychip",
			fmt.Sprintf("About %s of this was memory swap: the Mac ran low on memory and moved some of it to the SSD.", formatBytes(a.Swap))})
	}

	period := strings.TrimPrefix(a.WindowLabel, "the ")
	if a.Kind == alertDisk {
		v.Headline = diskHeadline(a.Disks)
		if len(a.Disks) > 0 {
			v.Lists = append(v.Lists, alertList{Title: "Where the writes went · " + period, Rows: groupRows(a.Disks)})
		}
		if len(a.Memory) > 0 {
			v.Lists = append(v.Lists, alertList{Title: "Most memory used while swapping · " + period, Rows: memoryRows(a.Memory),
				Note: "Likely causes, each at its peak: macOS doesn't record whose memory it moved. Quitting one that still uses a lot frees memory."})
		}
		apps := alertList{Title: "Apps writing the most · " + period, Rows: groupRows(a.Top), Processes: true}
		if len(apps.Rows) == 0 {
			apps.Note = "No single app stands out."
		}
		v.Lists = append(v.Lists, apps)
		v.Note = "If the apps don't add up to the total, the writer is a system process this tool can't see. Activity Monitor's Disk tab lists every process."
		return v
	}

	procs := alertList{Title: "Processes writing the most · last hour", Rows: targetRows(a.Targets), Processes: true}
	switch {
	case len(a.Targets) == 0:
		procs.Note = "The processes responsible have already exited."
	case len(a.Targets) > maxAlertRows:
		procs.Note = fmt.Sprintf("…and %d more.", len(a.Targets)-maxAlertRows)
	}
	v.Lists = append(v.Lists, procs)
	return v
}

// diskHeadline names the disk when one took nearly all the writes.
func diskHeadline(disks []groupTotal) string {
	var total uint64
	for _, d := range disks {
		total += d.Bytes
	}
	if len(disks) == 0 || total == 0 {
		return "Heavy writes to your disks"
	}
	if len(disks) == 1 || float64(disks[0].Bytes) >= 0.8*float64(total) {
		kind, model, _ := strings.Cut(disks[0].Name, " · ")
		if model != "" {
			return fmt.Sprintf("Heavy writes to your %s (%s)", strings.ToLower(kind[:1])+kind[1:], model)
		}
		return "Heavy writes to your " + strings.ToLower(kind[:1]) + kind[1:]
	}
	return "Heavy writes to your disks"
}

func limitPeriod(windowLabel string) string {
	if windowLabel == "the last hour" {
		return "per hour"
	}
	return "per " + strings.TrimPrefix(windowLabel, "the last ")
}

// wearText puts a daily write volume next to a typical SSD's rated life;
// paces that would take decades are left out as noise.
func wearText(perDay float64) string {
	if perDay <= 0 {
		return ""
	}
	days := typicalSSDEndurance / perDay
	var when string
	switch {
	case days < 1:
		when = "in less than a day"
	case days < 60:
		when = fmt.Sprintf("in about %.0f days", days)
	case days < 730:
		when = fmt.Sprintf("in about %.0f months", days/30)
	case days < 20*365:
		when = fmt.Sprintf("in about %.0f years", days/365)
	default:
		return ""
	}
	return "At this pace a typical 1 TB SSD, rated for about 600 TB of writes, would use up its rated life " + when + "."
}

func targetRows(targets []target) []alertRow {
	var top uint64
	for _, t := range targets {
		top = max(top, t.Bytes)
	}
	var rows []alertRow
	for i, t := range targets {
		if i == maxAlertRows {
			break
		}
		detail := t.Cmdline
		if detail == "" {
			detail = t.Path
		}
		detail = strings.TrimSpace(fmt.Sprintf("pid %d  %s", t.PID, truncate(detail, 300)))
		rows = append(rows, alertRow{Name: t.Name, Detail: detail, Amount: formatBytes(t.Bytes), Fraction: share(t.Bytes, top)})
	}
	return rows
}

func memoryRows(uses []memoryUse) []alertRow {
	var top uint64
	for _, u := range uses {
		top = max(top, u.Bytes)
	}
	var rows []alertRow
	for _, u := range uses[:min(len(uses), maxAlertRows)] {
		rows = append(rows, alertRow{Name: u.Name, Detail: truncate(u.Detail, 300), Amount: formatMemory(u.Bytes), Fraction: share(u.Bytes, top)})
	}
	return rows
}

func groupRows(groups []groupTotal) []alertRow {
	var top uint64
	for _, g := range groups {
		top = max(top, g.Bytes)
	}
	var rows []alertRow
	for i, g := range groups {
		if i == maxAlertRows {
			break
		}
		rows = append(rows, alertRow{Name: g.Name, Amount: formatBytes(g.Bytes), Fraction: share(g.Bytes, top)})
	}
	return rows
}

func share(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole)
}
