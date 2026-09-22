package main

import (
	"fmt"
	"time"
)

func formatTime(ts int64) string {
	if ts == 0 {
		return "never"
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04")
}

func formatAgo(ts int64) string {
	if ts == 0 {
		return "never"
	}
	return formatDuration(time.Now().Unix()-ts) + " ago"
}

func formatDuration(secs int64) string {
	if secs < 0 {
		secs = -secs
	}
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh%dm", secs/3600, (secs%3600)/60)
	default:
		return fmt.Sprintf("%dd%dh", secs/86400, (secs%86400)/3600)
	}
}

var byteUnits = []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}

func formatBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(byteUnits)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d %s", int64(v), byteUnits[i])
	}
	return fmt.Sprintf("%.1f %s", v, byteUnits[i])
}

func formatSpeed(n int64) string {
	if n <= 0 {
		return "—"
	}
	return formatBytes(n) + "/s"
}
