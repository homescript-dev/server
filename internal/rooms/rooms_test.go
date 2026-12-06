package rooms

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func touch(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestRooms(t *testing.T) {
	root := t.TempDir()
	rd := filepath.Join(root, "rooms")
	touch(t, filepath.Join(rd, "kitchen", "ceiling_light"), "")
	touch(t, filepath.Join(rd, "kitchen", "kettle_plug"), "")
	touch(t, filepath.Join(rd, "kitchen", "old_lamp.off"), "")
	touch(t, filepath.Join(rd, "kitchen", ".hidden"), "")
	touch(t, filepath.Join(rd, "downstairs", "hall_light"), "")
	if err := os.Symlink("../kitchen", filepath.Join(rd, "downstairs", "kitchen")); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(rd, "upstairs", "bedroom"), "../downstairs\n") // link file (Windows form)
	// cycle: kitchen -> downstairs -> kitchen
	if err := os.Symlink("../downstairs", filepath.Join(rd, "kitchen", "loop")); err != nil {
		t.Fatal(err)
	}

	r := New(root)
	if got := r.List(); !reflect.DeepEqual(got, []string{"downstairs", "kitchen", "upstairs"}) {
		t.Fatalf("list = %v", got)
	}
	want := []string{"ceiling_light", "hall_light", "kettle_plug"}
	for _, room := range []string{"kitchen", "downstairs", "upstairs"} {
		got, err := r.Devices(room)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v", room, got, err)
		}
	}
	if _, err := r.Devices("../rooms"); err == nil {
		t.Error("invalid name accepted")
	}
	if _, err := r.Devices("garage"); err == nil {
		t.Error("missing room accepted")
	}
	if got := r.Of("hall_light"); !reflect.DeepEqual(got, []string{"downstairs", "kitchen", "upstairs"}) {
		t.Errorf("of = %v", got)
	}
}
