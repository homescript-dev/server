package events

import (
	"fmt"
	"homescript-server/internal/executor"
	"homescript-server/internal/history"
	"homescript-server/internal/links"
	"homescript-server/internal/logger"
	"homescript-server/internal/types"
	"os"
	"path/filepath"
	"strings"
)

// Router routes events to appropriate Lua scripts
type Router struct {
	basePath string
	pool     *executor.Pool
	journal  *Journal

	// ModeEventsDir returns the active mode's events directory ("" if none).
	ModeEventsDir func() string
	// OnLink runs a link action found in an event directory: link is the
	// link path and target its resolved target (a scene, mode or script).
	OnLink func(event *types.Event, link, target string)
}

// LinkHit is a link action matched for an event.
type LinkHit struct {
	Link   string
	Target string
}

// findScripts returns the scripts for an event (links are not included).
func (r *Router) findScripts(event *types.Event) []string {
	scripts, _ := r.collect(event)
	return scripts
}

// collect scans the event directories: *.lua files are scripts, links
// (symlinks or link files) are actions. Hidden and *.off entries are
// skipped. For device events with an attribute, a link fires when its name
// equals the new value (e.g. a remote's action "single"), or for any change
// when it is named "any".
func (r *Router) collect(event *types.Event) (scripts []string, hits []LinkHit) {
	for _, dir := range r.eventDirs(event) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if links.Skipped(name) {
				continue
			}
			path := filepath.Join(dir, name)
			if strings.HasSuffix(name, ".lua") {
				if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
					scripts = append(scripts, path)
				}
				continue
			}
			target, ok := links.Resolve(r.basePath, path)
			if !ok || !linkMatches(name, event) {
				continue
			}
			hits = append(hits, LinkHit{Link: path, Target: target})
		}
	}
	return scripts, hits
}

func linkMatches(name string, event *types.Event) bool {
	if event.Source != "device" || event.Attribute == "" {
		return true
	}
	if strings.EqualFold(name, "any") {
		return event.Changed
	}
	return history.LooseEqual(event.Data[event.Attribute], name)
}

// New creates a new event router
func New(basePath string, pool *executor.Pool) *Router {
	return &Router{
		basePath: basePath,
		pool:     pool,
		journal:  NewJournal(5000),
	}
}

// rel returns path relative to the config directory (for display).
func (r *Router) rel(path string) string {
	if rel, err := filepath.Rel(r.basePath, path); err == nil {
		return rel
	}
	return path
}

// Journal returns the recent-events journal.
func (r *Router) Journal() *Journal {
	return r.journal
}

// RunScript queues a specific script (path under the config directory).
func (r *Router) RunScript(relPath string, event *types.Event) error {
	path, ok := safeDir(r.basePath, relPath)
	if !ok {
		return fmt.Errorf("script path outside config dir: %s", relPath)
	}
	if !strings.HasSuffix(path, ".lua") {
		return fmt.Errorf("not a Lua script: %s", relPath)
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	r.journal.Add(event, []string{r.rel(path)})
	if r.pool == nil {
		return fmt.Errorf("no worker pool")
	}
	return r.pool.Submit(executor.Task{ScriptPath: path, Event: event})
}

// GetBasePath returns the base path for event scripts
func (r *Router) GetBasePath() string {
	return r.basePath
}

// RouteEvent finds and executes scripts for the given event
func (r *Router) RouteEvent(event *types.Event) {
	scripts, hits := r.collect(event)
	names := make([]string, 0, len(scripts)+len(hits))
	for _, s := range scripts {
		names = append(names, r.rel(s))
	}
	for _, h := range hits {
		names = append(names, r.rel(h.Link)+" → "+r.rel(h.Target))
	}
	r.journal.Add(event, names)

	if r.OnLink != nil && len(hits) > 0 {
		// Off the MQTT handler goroutine: actions publish and may block.
		go func() {
			for _, h := range hits {
				r.OnLink(event, r.rel(h.Link), h.Target)
			}
		}()
	}

	if len(scripts) == 0 {
		// More detailed debug info for device events
		if event.Source == "device" && event.Device != "" && event.Attribute != "" {
			logger.Debug("No scripts found for event: %s/%s (device: %s, attribute: %s)",
				event.Source, event.Type, event.Device, event.Attribute)
		} else {
			logger.Debug("No scripts found for event: %s/%s", event.Source, event.Type)
		}
		return
	}

	logger.Debug("Found %d script(s) for event: %s/%s", len(scripts), event.Source, event.Type)
	if r.pool == nil {
		return
	}

	for _, scriptPath := range scripts {
		if err := r.pool.Submit(executor.Task{
			ScriptPath: scriptPath,
			Event:      event,
		}); err != nil {
			logger.Warn("Event %s/%s: %v", event.Source, event.Type, err)
		}
	}
}

// eventDirs returns the directories handling event: under events/ and
// under the active mode's events/.
func (r *Router) eventDirs(event *types.Event) []string {
	dirs := r.findScriptsIn(filepath.Join(r.basePath, "events"), event)
	if r.ModeEventsDir != nil {
		if md := r.ModeEventsDir(); md != "" {
			dirs = append(dirs, r.findScriptsIn(md, event)...)
		}
	}
	return dirs
}

func (r *Router) findScriptsIn(root string, event *types.Event) []string {
	var scripts []string

	switch event.Source {
	case "mqtt":
		scripts = append(scripts, r.findMQTTScripts(root, event)...)
	case "device":
		scripts = append(scripts, r.findDeviceScripts(root, event)...)
	case "time":
		scripts = append(scripts, r.findTimeScripts(root, event)...)
	case "state":
		scripts = append(scripts, r.findStateScripts(root, event)...)
	case "mode":
		if dir, ok := safeDir(filepath.Join(root, "mode"), event.Attribute); ok && event.Attribute != "" {
			scripts = append(scripts, r.findLuaFiles(dir)...)
		}
	}

	return scripts
}

func (r *Router) findMQTTScripts(root string, event *types.Event) []string {
	var scripts []string

	// Convert MQTT topic to file path
	// e.g., zigbee2mqtt/bedroom_light -> events/mqtt/zigbee2mqtt/bedroom_light
	topicPath := strings.ReplaceAll(event.Topic, "/", string(os.PathSeparator))
	basePath, ok := safeDir(filepath.Join(root, "mqtt"), topicPath)
	if !ok {
		return scripts
	}

	// Look for scripts in this directory
	scripts = append(scripts, r.findLuaFiles(basePath)...)

	return scripts
}

func (r *Router) findDeviceScripts(root string, event *types.Event) []string {
	var scripts []string

	if event.Device == "" {
		return scripts
	}

	devicePath, ok := safeDir(filepath.Join(root, "device"), event.Device)
	if !ok {
		return scripts
	}

	// If there's a specific attribute, look in that directory
	if event.Attribute != "" {
		attrPath, ok := safeDir(devicePath, event.Attribute)
		if !ok {
			return scripts
		}
		logger.Debug("Looking for device scripts in: %s", attrPath)
		scripts = append(scripts, r.findLuaFiles(attrPath)...)
		// Don't look in generic device directory to avoid duplicates
		return scripts
	}

	// Only look for generic device event handlers if no specific attribute
	logger.Debug("Looking for generic device scripts in: %s", devicePath)
	scripts = append(scripts, r.findLuaFiles(devicePath)...)

	return scripts
}

func (r *Router) findTimeScripts(root string, event *types.Event) []string {
	var scripts []string

	timePath, ok := safeDir(filepath.Join(root, "time"), event.Type)
	if !ok {
		return scripts
	}
	scripts = append(scripts, r.findLuaFiles(timePath)...)

	return scripts
}

func (r *Router) findStateScripts(root string, event *types.Event) []string {
	var scripts []string

	if event.Attribute == "" {
		return scripts
	}

	statePath, ok := safeDir(filepath.Join(root, "state"), event.Attribute)
	if !ok {
		return scripts
	}
	scripts = append(scripts, r.findLuaFiles(statePath)...)

	return scripts
}

// safeDir joins path elements under base and rejects any result that
// escapes base (e.g. an attribute name like "../../x" from a device payload).
func safeDir(base string, elems ...string) (string, bool) {
	joined := filepath.Join(append([]string{base}, elems...)...)
	rel, err := filepath.Rel(base, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		logger.Warn("Rejected event path outside %s: %v", base, elems)
		return "", false
	}
	return joined, true
}

func (r *Router) findLuaFiles(dir string) []string {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil
	}
	return []string{dir}
}
