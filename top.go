package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

type topRow struct {
	pid   int32
	start uint64
	rate  float64
	total uint64
}

type procKey struct {
	pid   int32
	start uint64
}

func runTop(args []string) error {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	interval := fs.Duration("interval", 2*time.Second, "time between samples")
	limit := fs.Int("n", 15, "rows to show")
	once := fs.Bool("once", false, "print one table and exit")
	sortBy := fs.String("sort", "rate", "rate (current write speed) or total (bytes written since each process started)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sortBy != "rate" && *sortBy != "total" {
		return fmt.Errorf("--sort must be rate or total")
	}
	if *interval < 500*time.Millisecond {
		*interval = 500 * time.Millisecond
	}

	src, err := newSource()
	if err != nil {
		return err
	}
	defer src.close()

	prev := make(map[procKey]uint64)
	names := make(map[procKey]procIdentity)
	var procBuf []procCounter
	var diskBuf []diskCounter
	prevDisk := make(map[string]uint64)
	lastTime := time.Now()

	snapshot := func() ([]topRow, uint64, bool, float64) {
		now := time.Now()
		elapsed := now.Sub(lastTime).Seconds()
		lastTime = now
		procs, perr := src.processes(procBuf[:0])
		procBuf = procs[:0]
		rows := make([]topRow, 0, len(procs))
		seen := make(map[procKey]struct{}, len(procs))
		if perr == nil {
			for _, p := range procs {
				k := procKey{p.PID, p.Start}
				seen[k] = struct{}{}
				var delta uint64
				if before, ok := prev[k]; ok && p.Written >= before {
					delta = p.Written - before
				}
				prev[k] = p.Written
				rows = append(rows, topRow{pid: p.PID, start: p.Start, rate: float64(delta) / elapsed, total: p.Written})
			}
		}
		for k := range prev {
			if _, ok := seen[k]; !ok {
				delete(prev, k)
				delete(names, k)
			}
		}
		disks, derr := src.disks(diskBuf[:0], true)
		diskBuf = disks[:0]
		var diskDelta uint64
		if derr == nil {
			for _, d := range disks {
				if before, ok := prevDisk[d.ID]; ok && d.Written >= before {
					diskDelta += d.Written - before
				}
				prevDisk[d.ID] = d.Written
			}
		}
		return rows, diskDelta, derr == nil, elapsed
	}

	snapshot()
	for {
		time.Sleep(*interval)
		rows, diskDelta, diskOK, elapsed := snapshot()
		if *sortBy == "total" {
			sort.Slice(rows, func(i, j int) bool { return rows[i].total > rows[j].total })
		} else {
			sort.Slice(rows, func(i, j int) bool {
				if rows[i].rate != rows[j].rate {
					return rows[i].rate > rows[j].rate
				}
				return rows[i].total > rows[j].total
			})
		}
		if len(rows) > *limit {
			rows = rows[:*limit]
		}
		if !*once {
			clearScreen()
		}
		printTop(src, rows, names, diskDelta, diskOK, elapsed)
		if *once {
			return nil
		}
	}
}

func printTop(src source, rows []topRow, names map[procKey]procIdentity, diskDelta uint64, diskOK bool, elapsed float64) {
	var b strings.Builder
	fmt.Fprintf(&b, "ssdwatch top  %s\n", time.Now().Format("15:04:05"))
	if diskOK {
		fmt.Fprintf(&b, "All disks: %s\n", formatRate(float64(diskDelta)/elapsed))
	} else {
		b.WriteString("All disks: unavailable\n")
	}
	fmt.Fprintf(&b, "\n%-12s %-12s %-7s %-22s %s\n", "WRITING NOW", "SINCE START", "PID", "APP", "PROCESS")
	for _, r := range rows {
		k := procKey{r.pid, r.start}
		id, ok := names[k]
		if !ok {
			id, _ = src.identify(r.pid, r.start)
			if id.Group == "" {
				id.Group = "?"
			}
			names[k] = id
		}
		detail := id.Cmdline
		if detail == "" {
			detail = id.Path
		}
		fmt.Fprintf(&b, "%-12s %-12s %-7d %-22s %s\n",
			formatRate(r.rate), formatBytes(r.total), r.pid, truncate(id.Group, 22), truncate(detail, 80))
	}
	b.WriteString("\n" + visibilityNote + "\n")
	os.Stdout.WriteString(b.String())
}
