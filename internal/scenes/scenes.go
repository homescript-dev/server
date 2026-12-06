// Package scenes loads and applies scenes: named sets of device attribute
// values stored as YAML files in config/scenes/<name>.yaml.
//
//	devices:
//	  living_room_lamp:
//	    state: "ON"
//	    brightness: 120
//	  tv:
//	    state: "OFF"
package scenes

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Scene is a named set of device states.
type Scene struct {
	Name        string                            `yaml:"-" json:"name"`
	Description string                            `yaml:"description,omitempty" json:"description,omitempty"`
	Devices     map[string]map[string]interface{} `yaml:"devices" json:"devices"`
}

// DefaultCaptureAttrs are captured when scene.capture is called without an attribute list.
var DefaultCaptureAttrs = []string{
	"state", "brightness", "color_temp", "color", "position", "tilt",
	"temperature", "hvac_mode", "fan_mode", "preset_mode", "percentage",
}

// Manager holds scenes loaded from a directory.
type Manager struct {
	dir    string
	mu     sync.RWMutex
	scenes map[string]*Scene
}

// New creates a manager for dir (scenes are loaded by Load).
func New(dir string) *Manager {
	return &Manager{dir: dir, scenes: make(map[string]*Scene)}
}

// Dir returns the scenes directory.
func (m *Manager) Dir() string { return m.dir }

// ValidName reports whether name can be used as a scene file name.
func ValidName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}

// Load (re)reads all *.yaml / *.yml files. A missing directory means no scenes.
func (m *Manager) Load() error {
	entries, err := os.ReadDir(m.dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	loaded := make(map[string]*Scene)
	var errs []string
	for _, e := range entries {
		name := e.Name()
		ext := filepath.Ext(name)
		if e.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.dir, name))
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		var sc Scene
		if err := yaml.Unmarshal(data, &sc); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		sc.Name = strings.TrimSuffix(name, ext)
		loaded[sc.Name] = &sc
	}

	m.mu.Lock()
	m.scenes = loaded
	m.mu.Unlock()

	if len(errs) > 0 {
		return fmt.Errorf("scene errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

// List returns scene names sorted.
func (m *Manager) List() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.scenes))
	for n := range m.scenes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Get returns a scene by name.
func (m *Manager) Get(name string) (*Scene, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sc, ok := m.scenes[name]
	return sc, ok
}

// Apply sets every device of the scene via set. All devices are attempted;
// the returned error lists the failures.
func (m *Manager) Apply(name string, set func(id string, attrs map[string]interface{}) error) error {
	sc, ok := m.Get(name)
	if !ok {
		return fmt.Errorf("scene not found: %s", name)
	}
	ids := make([]string, 0, len(sc.Devices))
	for id := range sc.Devices {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var errs []string
	for _, id := range ids {
		if err := set(id, sc.Devices[id]); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", id, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("scene %s: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// Capture builds a scene from the current state of devices (only attrs that
// are present), writes it to <dir>/<name>.yaml and registers it.
func (m *Manager) Capture(name string, ids, attrs []string, get func(id string) (map[string]interface{}, error)) (*Scene, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid scene name: %q", name)
	}
	if len(attrs) == 0 {
		attrs = DefaultCaptureAttrs
	}

	sc := &Scene{Name: name, Devices: make(map[string]map[string]interface{})}
	for _, id := range ids {
		state, err := get(id)
		if err != nil {
			return nil, err
		}
		vals := make(map[string]interface{})
		for _, a := range attrs {
			if v, ok := state[a]; ok && v != nil {
				vals[a] = v
			}
		}
		if len(vals) > 0 {
			sc.Devices[id] = vals
		}
	}
	if len(sc.Devices) == 0 {
		return nil, fmt.Errorf("nothing to capture for scene %s", name)
	}

	data, err := yaml.Marshal(sc)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.dir, 0755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(m.dir, name+".yaml"), data, 0644); err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.scenes[name] = sc
	m.mu.Unlock()
	return sc, nil
}
