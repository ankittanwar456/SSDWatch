package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const appDirName = "SSDWriteWatcher"

type config struct {
	PollSeconds int `json:"pollSeconds"`

	// An app (all its helper processes together) is flagged when it writes
	// more than this within the window.
	AppHourLimitGB float64 `json:"appHourLimitGB"`
	AppDayLimitGB  float64 `json:"appDayLimitGB"`

	// Whole-disk limits catch writers this tool cannot attribute
	// (other users' or system processes, short-lived processes).
	DiskHourLimitGB float64 `json:"diskHourLimitGB"`
	DiskDayLimitGB  float64 `json:"diskDayLimitGB"`

	// 0 disables. When set, a single process that writes more than this in
	// one hour is terminated without asking, and you are told afterwards.
	// It is judged per process so a grouping mistake can never get an
	// innocent process killed.
	AutoQuitProcessHourLimitGB float64 `json:"autoQuitProcessHourLimitGB"`

	RemindAfterMinutes  int      `json:"remindAfterMinutes"`
	IncludeExternalDisk bool     `json:"includeExternalDisks"`
	Ignore              []string `json:"ignore"`
}

func defaultConfig() config {
	return config{
		PollSeconds:                10,
		AppHourLimitGB:             20,
		AppDayLimitGB:              100,
		DiskHourLimitGB:            60,
		DiskDayLimitGB:             400,
		AutoQuitProcessHourLimitGB: 0,
		RemindAfterMinutes:         60,
		IncludeExternalDisk:        true,
		Ignore:                     []string{},
	}
}

func (c *config) normalize() {
	d := defaultConfig()
	if c.PollSeconds < 2 {
		c.PollSeconds = d.PollSeconds
	}
	if c.PollSeconds > 300 {
		c.PollSeconds = 300
	}
	if c.RemindAfterMinutes < 1 {
		c.RemindAfterMinutes = d.RemindAfterMinutes
	}
}

func (c *config) isIgnored(group string) bool {
	for _, name := range c.Ignore {
		if strings.EqualFold(strings.TrimSpace(name), group) {
			return true
		}
	}
	return false
}

func appDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appDirName), nil
}

func defaultConfigPath() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// loadConfig writes the defaults to disk on first use so there is a file to edit.
func loadConfig(path string) (config, time.Time, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := saveConfig(path, cfg); err != nil {
			return cfg, time.Time{}, err
		}
		return cfg, modTime(path), nil
	}
	if err != nil {
		return cfg, time.Time{}, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return defaultConfig(), modTime(path), fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.normalize()
	return cfg, modTime(path), nil
}

func saveConfig(path string, cfg config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func modTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}
