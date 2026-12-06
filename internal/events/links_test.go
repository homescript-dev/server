package events

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"homescript-server/internal/types"
)

func mkf(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestLinksAndModeOverlay(t *testing.T) {
	root := t.TempDir()
	mkf(t, filepath.Join(root, "scenes", "evening.yaml"), "devices: {}")
	if err := os.MkdirAll(filepath.Join(root, "modes", "night"), 0755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "events", "device", "remote", "action")
	mkf(t, filepath.Join(dir, "toggle.lua"), "-- script")
	mkf(t, filepath.Join(dir, "old.lua.off"), "-- disabled")
	mkf(t, filepath.Join(dir, "double"), "../../../../modes/night") // link file to a mode
	if err := os.Symlink("../../../../scenes/evening.yaml", filepath.Join(dir, "single")); err != nil {
		t.Fatal(err)
	}
	// only active in the night mode
	mkf(t, filepath.Join(root, "modes", "night", "events", "device", "remote", "action", "night.lua"), "-- night")

	r := New(root, nil)
	mode := ""
	r.ModeEventsDir = func() string {
		if mode == "" {
			return ""
		}
		return filepath.Join(root, "modes", mode, "events")
	}
	hits := make(chan string, 10)
	r.OnLink = func(e *types.Event, link, target string) { hits <- link + "=" + filepath.Base(target) }

	ev := func(action string) *types.Event {
		return &types.Event{Source: "device", Type: "state_change", Device: "remote", Attribute: "action",
			Data: map[string]interface{}{"action": action}, Changed: true, Timestamp: time.Now()}
	}

	scripts, links := r.collect(ev("single"))
	if len(scripts) != 1 || filepath.Base(scripts[0]) != "toggle.lua" || len(links) != 1 {
		t.Fatalf("single: scripts=%v links=%v", scripts, links)
	}

	mode = "night"
	scripts, _ = r.collect(ev("double"))
	names := []string{}
	for _, s := range scripts {
		names = append(names, filepath.Base(s))
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "night.lua" || names[1] != "toggle.lua" {
		t.Fatalf("mode overlay scripts = %v", names)
	}

	r.RouteEvent(ev("double"))
	select {
	case h := <-hits:
		if h != "events/device/remote/action/double=night" {
			t.Fatalf("hit = %s", h)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("link not run")
	}
	r.RouteEvent(ev("hold"))
	select {
	case h := <-hits:
		t.Fatalf("unexpected hit %s", h)
	case <-time.After(100 * time.Millisecond):
	}
}
