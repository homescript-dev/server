// Package rooms reads device groups from directories:
//
//	rooms/
//	├── kitchen/
//	│   ├── ceiling_light        # empty file named after a device id
//	│   └── kettle_plug
//	└── downstairs/
//	    ├── kitchen -> ../kitchen    # link to another room: nested group
//	    └── hall_light
//
// Rooms are read from disk on every call, so edits apply immediately.
package rooms

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"homescript-server/internal/links"
)

// Rooms reads configPath/rooms.
type Rooms struct {
	root string
}

// New creates a reader for configPath/rooms.
func New(configPath string) *Rooms {
	return &Rooms{root: configPath}
}

func (r *Rooms) dir() string { return filepath.Join(r.root, "rooms") }

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) && !links.Skipped(name)
}

// List returns room names.
func (r *Rooms) List() []string {
	entries, err := os.ReadDir(r.dir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if validName(e.Name()) && (e.IsDir() || e.Type()&os.ModeSymlink != 0) {
			if fi, err := os.Stat(filepath.Join(r.dir(), e.Name())); err == nil && fi.IsDir() {
				out = append(out, e.Name())
			}
		}
	}
	sort.Strings(out)
	return out
}

// Devices returns the device ids of a room, including nested rooms
// (deduplicated, sorted).
func (r *Rooms) Devices(name string) ([]string, error) {
	if !validName(name) {
		return nil, fmt.Errorf("invalid room name %q", name)
	}
	dir := filepath.Join(r.dir(), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("room %q not found", name)
	}
	set := map[string]bool{}
	r.collect(dir, set, map[string]bool{})
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (r *Rooms) collect(dir string, set, visiting map[string]bool) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || visiting[real] {
		return // missing or a cycle
	}
	visiting[real] = true
	defer delete(visiting, real)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !validName(name) {
			continue
		}
		path := filepath.Join(dir, name)
		if target, ok := links.Resolve(r.root, path); ok {
			// A link to another room is a nested group.
			if fi, err := os.Stat(target); err == nil && fi.IsDir() && links.Inside(r.dir(), target) {
				r.collect(target, set, visiting)
			}
			continue
		}
		if e.IsDir() {
			r.collect(path, set, visiting) // sub-room
			continue
		}
		if e.Type().IsRegular() {
			set[name] = true // a file named after a device
		}
	}
}

// Of returns the rooms that contain a device directly or through nesting.
func (r *Rooms) Of(device string) []string {
	var out []string
	for _, room := range r.List() {
		ids, _ := r.Devices(room)
		for _, id := range ids {
			if id == device {
				out = append(out, room)
				break
			}
		}
	}
	return out
}
