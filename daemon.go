package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

type choice int

const (
	choiceDismissed choice = iota
	choiceRemind
	choiceMute
	choiceQuit
)

type promptResult struct {
	alert  alert
	choice choice
}

var (
	errAlreadyRunning = errors.New("another ssdwatch is already running")
	errProcessGone    = errors.New("process already exited")
)

const muteDuration = 24 * time.Hour

func runDaemon(cfgPath string, dryRun bool) error {
	debug.SetGCPercent(25)
	debug.SetMemoryLimit(24 << 20)

	dir, err := appDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	events := &eventLog{path: filepath.Join(dir, "events.log"), echo: dryRun, lastLimited: map[string]time.Time{}}

	release, err := acquireSingleInstance(dir)
	if errors.Is(err, errAlreadyRunning) {
		fmt.Fprintln(os.Stderr, err)
		return nil
	}
	if err != nil {
		return err
	}
	defer release()

	cfg, cfgMod, err := loadConfig(cfgPath)
	if err != nil {
		events.write("config error, using defaults: %v", err)
	}

	src, err := newSource()
	if err != nil {
		return err
	}
	defer src.close()

	m := newMonitor(src, cfg, int32(os.Getpid()))
	results := make(chan promptResult)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	events.write("started (poll %ds, app limits %g GB/h %g GB/day, disk limits %g GB/h %g GB/day)",
		cfg.PollSeconds, cfg.AppHourLimitGB, cfg.AppDayLimitGB, cfg.DiskHourLimitGB, cfg.DiskDayLimitGB)

	ticker := time.NewTicker(time.Duration(cfg.PollSeconds) * time.Second)
	defer ticker.Stop()
	lastConfigCheck := time.Now()
	var lastAutostartCheck time.Time

	tick := func(now time.Time) {
		// A bug in one sample must not stop the watcher until the next sign-in.
		defer func() {
			if r := recover(); r != nil {
				events.writeLimited(fmt.Sprint(r), "internal error, still watching: %v", r)
			}
		}()
		if !dryRun && now.Sub(lastAutostartCheck) >= time.Hour {
			lastAutostartCheck = now
			keepAutostart()
		}
		if now.Sub(lastConfigCheck) >= time.Minute {
			lastConfigCheck = now
			if mod := modTime(cfgPath); !mod.Equal(cfgMod) {
				newCfg, newMod, err := loadConfig(cfgPath)
				cfgMod = newMod
				if err != nil {
					events.write("config error, keeping previous settings: %v", err)
				} else {
					if newCfg.PollSeconds != m.cfg.PollSeconds {
						ticker.Reset(time.Duration(newCfg.PollSeconds) * time.Second)
					}
					m.cfg = newCfg
					events.write("config reloaded")
				}
			}
		}
		if err := m.sample(now); err != nil {
			events.writeLimited(err.Error(), "sampling processes failed: %v", err)
		}
		for _, a := range m.evaluate(now) {
			handleAlert(m, a, now, results, events, dryRun)
		}
	}

	tick(time.Now())
	for {
		select {
		case now := <-ticker.C:
			tick(now)
		case r := <-results:
			applyChoice(m, r, time.Now(), events)
		case <-stop:
			events.write("stopped")
			return nil
		}
	}
}

func handleAlert(m *monitor, a alert, now time.Time, results chan<- promptResult, events *eventLog, dryRun bool) {
	remind := now.Add(time.Duration(m.cfg.RemindAfterMinutes) * time.Minute)
	if a.AutoQuit {
		events.write("AUTO-QUIT %s: %s", a.Group, a.summary())
		failed := terminateTargets(a.Targets, events, dryRun)
		m.markStopped(a, now)
		if !dryRun {
			goSafe(func() { notify(a.title(), a.message()+failureNote(failed)) })
		}
		return
	}
	events.write("ALERT %s", a.summary())
	m.setPrompting(a, true)
	if dryRun {
		fmt.Printf("---- %s\n%s\n", a.title(), a.message())
		m.snooze(a, remind)
		return
	}
	canQuit := a.Kind == alertApp && len(a.Targets) > 0
	go func() {
		c := choiceDismissed
		// Always answer, or the app would stay marked as prompting forever.
		defer func() {
			recover()
			results <- promptResult{alert: a, choice: c}
		}()
		c = prompt(a.title(), a.summary(), a.message(), canQuit)
	}()
}

func goSafe(fn func()) {
	go func() {
		defer func() { recover() }()
		fn()
	}()
}

func applyChoice(m *monitor, r promptResult, now time.Time, events *eventLog) {
	m.setPrompting(r.alert, false)
	remind := now.Add(time.Duration(m.cfg.RemindAfterMinutes) * time.Minute)
	switch r.choice {
	case choiceQuit:
		events.write("user chose quit for %s", r.alert.Group)
		// The dialog may have been open for minutes: take a fresh snapshot so
		// helpers that restarted meanwhile are included.
		if err := m.sample(now); err != nil {
			events.write("could not refresh processes before quitting %s: %v", r.alert.Group, err)
			goSafe(func() {
				notify("SSD Write Watcher could not stop "+r.alert.Group, "Reading the process list failed: "+err.Error())
			})
			m.snooze(r.alert, remind)
			return
		}
		targets := m.liveTargets(r.alert, now)
		if len(targets) == 0 {
			events.write("%s has no running writers left", r.alert.Group)
		}
		failed := terminateTargets(targets, events, false)
		m.markStopped(r.alert, now)
		if len(failed) > 0 {
			goSafe(func() {
				notify("SSD Write Watcher could not stop "+r.alert.Group, strings.TrimSpace(failureNote(failed)))
			})
		}
	case choiceMute:
		events.write("user muted %s for 24h", r.alert.Group)
		m.mute(r.alert, now.Add(muteDuration))
	default:
		m.snooze(r.alert, remind)
	}
}

// terminateTargets returns a line per process that could not be stopped.
func terminateTargets(targets []target, events *eventLog, dryRun bool) []string {
	var failed []string
	for _, t := range targets {
		if dryRun {
			events.write("dry run: would terminate pid %d (%s)", t.PID, t.Name)
			continue
		}
		err := terminateProcess(t.PID, t.Start)
		switch {
		case errors.Is(err, errProcessGone):
			events.write("pid %d (%s) had already exited", t.PID, t.Name)
		case err != nil:
			events.write("could not terminate pid %d (%s): %v", t.PID, t.Name, err)
			failed = append(failed, fmt.Sprintf("%s (pid %d): %v", t.Name, t.PID, err))
		default:
			events.write("terminated pid %d (%s)", t.PID, t.Name)
		}
	}
	return failed
}

func failureNote(failed []string) string {
	if len(failed) == 0 {
		return ""
	}
	return "\nCould not stop:\n" + strings.Join(failed, "\n") + "\n"
}

// eventLog is the watcher's only regular disk write: one short line per
// start, stop, warning or action, capped at two 1 MB files.
type eventLog struct {
	path        string
	echo        bool
	lastLimited map[string]time.Time
}

const maxEventLogBytes = 1 << 20

// writeLimited logs a repeating problem at most once an hour, so a fault that
// recurs every sample can't turn the log itself into a steady writer.
func (l *eventLog) writeLimited(key string, format string, args ...any) {
	now := time.Now()
	if last, ok := l.lastLimited[key]; ok && now.Sub(last) < time.Hour {
		return
	}
	if len(l.lastLimited) > 100 {
		clear(l.lastLimited)
	}
	l.lastLimited[key] = now
	l.write(format, args...)
}

func (l *eventLog) write(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05 ") + strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " ") + "\n"
	if l.echo {
		fmt.Print(line)
	}
	if info, err := os.Stat(l.path); err == nil && info.Size() > maxEventLogBytes {
		_ = os.Rename(l.path, l.path+".1")
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}
