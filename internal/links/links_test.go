package links

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestResolve(t *testing.T) {
	root := t.TempDir()
	scene := filepath.Join(root, "scenes", "evening.yaml")
	write(t, scene, "devices: {}\n")
	evdir := filepath.Join(root, "events", "device", "remote", "action")
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	write(t, outside, "x")

	// real symlink
	if err := os.MkdirAll(evdir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../scenes/evening.yaml", filepath.Join(evdir, "single")); err != nil {
		t.Fatal(err)
	}
	// link file, Windows separators and trailing newline
	write(t, filepath.Join(evdir, "double"), `..\..\..\..\scenes\evening.yaml`+"\r\n")
	// not links
	write(t, filepath.Join(evdir, "toggle.lua"), "../../../../scenes/evening.yaml")
	write(t, filepath.Join(evdir, "empty"), "")
	write(t, filepath.Join(evdir, "notes"), "turn on\nthe light")
	write(t, filepath.Join(evdir, "missing"), "../../../../scenes/nope.yaml")
	write(t, filepath.Join(evdir, "escape"), "../../../../../"+filepath.Base(filepath.Dir(outside))+"/secret.yaml")
	write(t, filepath.Join(evdir, "abs"), scene)
	if err := os.Symlink(outside, filepath.Join(evdir, "abs_symlink")); err != nil {
		t.Fatal(err)
	}
	// a symlink inside root that points outside must not be followed out
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "sneaky")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(evdir, "via_sneaky"), "../../../../sneaky/secret.yaml")

	for _, name := range []string{"single", "double"} {
		target, ok := Resolve(root, filepath.Join(evdir, name))
		if !ok || target != scene {
			t.Errorf("%s: got %q %v, want %q", name, target, ok, scene)
		}
	}
	for _, name := range []string{"toggle.lua", "empty", "notes", "missing", "escape", "abs", "abs_symlink", "via_sneaky", "nonexistent"} {
		if target, ok := Resolve(root, filepath.Join(evdir, name)); ok {
			t.Errorf("%s resolved to %s", name, target)
		}
	}
}

func TestSkipped(t *testing.T) {
	for name, want := range map[string]bool{".hidden.lua": true, "a.lua.off": true, "a.off": true, "a.lua": false, "single": false} {
		if Skipped(name) != want {
			t.Errorf("Skipped(%q) = %v", name, !want)
		}
	}
}
