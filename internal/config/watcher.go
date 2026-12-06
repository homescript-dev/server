package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Fingerprint summarizes modification time and size of the given files and
// of the files directly inside the given directories. Missing paths count
// as absent, so creating or deleting a file changes the fingerprint.
func Fingerprint(paths ...string) string {
	var parts []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			parts = append(parts, p+":-")
			continue
		}
		if !info.IsDir() {
			parts = append(parts, fmt.Sprintf("%s:%d:%d", p, info.ModTime().UnixNano(), info.Size()))
			continue
		}
		entries, _ := os.ReadDir(p)
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && !fi.IsDir() {
				parts = append(parts, fmt.Sprintf("%s:%d:%d", filepath.Join(p, e.Name()), fi.ModTime().UnixNano(), fi.Size()))
			}
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// Watch polls paths every interval and calls onChange after they changed
// and then stayed unchanged for one more interval (so half-written files
// are not loaded). It returns when stop is closed.
func Watch(paths []string, interval time.Duration, stop <-chan struct{}, onChange func()) {
	last := Fingerprint(paths...)
	pending := ""
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		cur := Fingerprint(paths...)
		switch {
		case cur == last:
			pending = ""
		case cur != pending:
			pending = cur // changed: wait until it settles
		default:
			last, pending = cur, ""
			onChange()
		}
	}
}
