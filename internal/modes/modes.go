// Package modes manages home modes stored as directories:
//
//	modes/
//	├── current -> night          # active mode: symlink, or a file holding "night"
//	├── night/
//	│   ├── enter/                # run in name order when the mode is entered:
//	│   │   ├── 10-dim -> ../../../scenes/evening.yaml   # link to a scene
//	│   │   └── 20-log.lua                               # or a script
//	│   └── events/               # automations active only in this mode
//	└── away/
package modes

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"homescript-server/internal/links"
)

// Action is one step of entering a mode: a scene to apply or a script to run.
type Action struct {
	Scene  string // scene name (scenes/<name>.yaml)
	Script string // script path relative to the config directory
	Source string // entry in enter/, relative to the config directory
}

// Manager reads and switches modes. State lives on disk only, so edits
// and `ln -sfn` by hand are picked up immediately.
type Manager struct {
	root string // config directory
	mu   sync.Mutex
}

// New creates a manager for configPath/modes.
func New(configPath string) *Manager {
	return &Manager{root: configPath}
}

func (m *Manager) dir() string { return filepath.Join(m.root, "modes") }

// ValidName reports whether name can be a mode.
func ValidName(name string) bool {
	return name != "" && name != "current" && !links.Skipped(name) && !strings.ContainsAny(name, `/\ `) && name != ".."
}

// List returns the defined modes.
func (m *Manager) List() []string {
	entries, err := os.ReadDir(m.dir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && ValidName(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// Current returns the active mode ("" if none or invalid).
func (m *Manager) Current() string {
	path := filepath.Join(m.dir(), "current")
	fi, err := os.Lstat(path)
	if err != nil {
		return ""
	}
	var name string
	if fi.Mode()&os.ModeSymlink != 0 {
		dest, err := os.Readlink(path)
		if err != nil {
			return ""
		}
		name = filepath.Base(filepath.Clean(dest))
	} else if fi.Mode().IsRegular() && fi.Size() < 256 {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		name = filepath.Base(filepath.Clean(strings.ReplaceAll(strings.TrimSpace(string(data)), `\`, "/")))
	}
	if !ValidName(name) {
		return ""
	}
	if fi, err := os.Stat(filepath.Join(m.dir(), name)); err != nil || !fi.IsDir() {
		return ""
	}
	return name
}

// EventsDir returns the events directory of the active mode ("" if none).
func (m *Manager) EventsDir() string {
	if cur := m.Current(); cur != "" {
		return filepath.Join(m.dir(), cur, "events")
	}
	return ""
}

// ModeOf returns the mode name if path is a mode directory.
func (m *Manager) ModeOf(path string) (string, bool) {
	rel, err := filepath.Rel(m.dir(), path)
	if err != nil || strings.Contains(rel, string(filepath.Separator)) || !ValidName(rel) {
		return "", false
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return "", false
	}
	return rel, true
}

// Set makes name the active mode and returns the previous one and the
// actions of its enter/ directory (the caller runs them). The current link
// keeps its form: a symlink stays a symlink, a file stays a file.
func (m *Manager) Set(name string) (previous string, actions []Action, err error) {
	if !ValidName(name) {
		return "", nil, fmt.Errorf("invalid mode name %q", name)
	}
	if fi, err := os.Stat(filepath.Join(m.dir(), name)); err != nil || !fi.IsDir() {
		return "", nil, fmt.Errorf("mode %q does not exist (create modes/%s/)", name, name)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	previous = m.Current()
	path := filepath.Join(m.dir(), "current")
	tmp := path + ".tmp"
	_ = os.Remove(tmp)

	asFile := false
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		asFile = true
	}
	if !asFile {
		if err := os.Symlink(name, tmp); err != nil {
			asFile = true // no symlink support (Windows without developer mode)
		}
	}
	if asFile {
		if err := os.WriteFile(tmp, []byte(name+"\n"), 0644); err != nil {
			return previous, nil, err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return previous, nil, err
	}
	return previous, m.enterActions(name), nil
}

// enterActions lists the steps in modes/<name>/enter in name order.
func (m *Manager) enterActions(name string) []Action {
	dir := filepath.Join(m.dir(), name, "enter")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Action
	for _, e := range entries {
		if links.Skipped(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		source, _ := filepath.Rel(m.root, path)
		target := path
		if t, ok := links.Resolve(m.root, path); ok {
			target = t
		} else if !strings.HasSuffix(e.Name(), ".lua") {
			continue
		}
		if a, ok := Classify(m.root, target); ok && a.Scene+a.Script != "" {
			a.Source = source
			out = append(out, a)
		}
	}
	return out
}

// Classify maps a link target to an action: scenes/<name>.yaml is a scene,
// a .lua file is a script. Mode targets are handled by the caller (ModeOf).
func Classify(root, target string) (Action, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return Action{}, false
	}
	rel = filepath.ToSlash(rel)
	switch {
	case strings.HasPrefix(rel, "scenes/") && (strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml")):
		base := filepath.Base(rel)
		return Action{Scene: strings.TrimSuffix(base, filepath.Ext(base))}, true
	case strings.HasSuffix(rel, ".lua"):
		return Action{Script: rel}, true
	}
	return Action{}, false
}
