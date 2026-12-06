package modes

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func mk(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestModes(t *testing.T) {
	root := t.TempDir()
	mk(t, filepath.Join(root, "scenes", "evening.yaml"), "devices: {}\n")
	mk(t, filepath.Join(root, "modes", "night", "enter", "20-log.lua"), "log.info('night')")
	mk(t, filepath.Join(root, "modes", "night", "enter", "30-old.lua.off"), "")
	mk(t, filepath.Join(root, "modes", "night", "enter", "15-dim"), "../../../scenes/evening.yaml\n") // link file
	if err := os.Symlink("../../../scenes/evening.yaml", filepath.Join(root, "modes", "night", "enter", "10-scene")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "modes", "away", "events"), 0755); err != nil {
		t.Fatal(err)
	}

	m := New(root)
	if got := m.List(); !reflect.DeepEqual(got, []string{"away", "night"}) {
		t.Fatalf("list = %v", got)
	}
	if m.Current() != "" || m.EventsDir() != "" {
		t.Fatal("no mode expected initially")
	}

	prev, actions, err := m.Set("night")
	if err != nil || prev != "" {
		t.Fatalf("set: %v %q", err, prev)
	}
	want := []Action{
		{Scene: "evening", Source: "modes/night/enter/10-scene"},
		{Scene: "evening", Source: "modes/night/enter/15-dim"},
		{Script: "modes/night/enter/20-log.lua", Source: "modes/night/enter/20-log.lua"},
	}
	if !reflect.DeepEqual(actions, want) {
		t.Fatalf("actions = %+v", actions)
	}
	if fi, _ := os.Lstat(filepath.Join(root, "modes", "current")); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("current should be a symlink")
	}
	if m.Current() != "night" {
		t.Fatalf("current = %q", m.Current())
	}

	// A file-form current (Windows clone) stays a file.
	cur := filepath.Join(root, "modes", "current")
	_ = os.Remove(cur)
	mk(t, cur, "night\n")
	if m.Current() != "night" {
		t.Fatal("file-form current not read")
	}
	prev, _, err = m.Set("away")
	if err != nil || prev != "night" || m.Current() != "away" {
		t.Fatalf("set away: %v %q %q", err, prev, m.Current())
	}
	if fi, _ := os.Lstat(cur); !fi.Mode().IsRegular() {
		t.Error("file-form current turned into a symlink")
	}
	if m.EventsDir() != filepath.Join(root, "modes", "away", "events") {
		t.Errorf("events dir = %s", m.EventsDir())
	}

	if _, _, err := m.Set("party"); err == nil {
		t.Error("unknown mode accepted")
	}
	if _, _, err := m.Set("../x"); err == nil {
		t.Error("invalid name accepted")
	}
	if name, ok := m.ModeOf(filepath.Join(root, "modes", "night")); !ok || name != "night" {
		t.Errorf("ModeOf = %q %v", name, ok)
	}
}
