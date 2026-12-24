package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// formatBytes uses decimal units because SSD endurance (TBW) is rated in them.
func formatBytes(b uint64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	value := float64(b)
	suffixes := []string{"KB", "MB", "GB", "TB", "PB"}
	i := -1
	for value >= unit && i < len(suffixes)-1 {
		value /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", value, suffixes[i])
}

// formatMemory uses binary units so the numbers match Activity Monitor.
func formatMemory(b uint64) string {
	if b < 1<<30 {
		return fmt.Sprintf("%d MB", b>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
}

func formatRate(bytesPerSecond float64) string {
	if bytesPerSecond < 0 {
		bytesPerSecond = 0
	}
	return formatBytes(uint64(bytesPerSecond)) + "/s"
}

func gb(v float64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v * 1e9)
}

func baseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "unknown"
	}
	return filepath.Base(p)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - 1
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// diskLabel names a disk the way a person would recognise it, such as
// "External SSD · Samsung PSSD T7".
func diskLabel(external bool, kind, model string) string {
	if kind == "" {
		kind = "disk"
	}
	label := "Internal " + kind
	if external {
		label = "External " + kind
	}
	if model = strings.TrimSpace(model); model != "" {
		label += " · " + model
	}
	return label
}
