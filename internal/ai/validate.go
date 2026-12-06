package ai

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	lua "github.com/yuin/gopher-lua"
	"gopkg.in/yaml.v3"

	"homescript-server/internal/scenes"
)

// validateFile checks one generated file. Allowed:
//
//	events/.../*.lua, modes/<m>/events/.../*.lua, modes/<m>/enter/*.lua  scripts
//	same dirs, no extension                                               link files
//	scenes/<name>.yaml                                                    scenes
//	rooms/<room>/<device_id> (empty) or a link file to another room       rooms
func (a *Assistant) validateFile(clean, content string, known map[string]bool, g generated) []string {
	var problems []string
	parts := strings.Split(clean, "/")
	eventPath := ""
	switch {
	case parts[0] == "events":
		eventPath = clean
	case parts[0] == "modes" && len(parts) >= 4 && parts[2] == "events":
		eventPath = strings.Join(parts[2:], "/")
	case parts[0] == "modes" && len(parts) == 4 && parts[2] == "enter":
		eventPath = "enter"
	}

	switch {
	case eventPath != "":
		if eventPath != "enter" {
			if ep := strings.Split(eventPath, "/"); len(ep) >= 3 && ep[1] == "device" && !known[ep[2]] {
				problems = append(problems, fmt.Sprintf("%s: unknown device id %q in path", clean, ep[2]))
			}
		}
		if strings.HasSuffix(clean, ".lua") {
			problems = append(problems, a.validateLua(clean, content, known)...)
		} else if path.Ext(clean) != "" {
			problems = append(problems, clean+": scripts must end with .lua; links have no extension")
		} else {
			problems = append(problems, a.validateLink(clean, content, g, "scenes/*.yaml, modes/<name> or a .lua script")...)
		}
	case parts[0] == "scenes":
		if len(parts) != 2 || !strings.HasSuffix(clean, ".yaml") {
			return append(problems, clean+": scenes must be scenes/<name>.yaml")
		}
		var sc scenes.Scene
		if err := yaml.Unmarshal([]byte(content), &sc); err != nil {
			return append(problems, fmt.Sprintf("%s: YAML error: %v", clean, err))
		}
		if len(sc.Devices) == 0 {
			problems = append(problems, clean+": scene has no devices")
		}
		for id := range sc.Devices {
			if !known[id] {
				problems = append(problems, fmt.Sprintf("%s: unknown device id %q", clean, id))
			}
		}
	case parts[0] == "rooms" && len(parts) == 3:
		if strings.TrimSpace(content) == "" {
			if !known[parts[2]] {
				problems = append(problems, fmt.Sprintf("%s: unknown device id %q", clean, parts[2]))
			}
		} else {
			problems = append(problems, a.validateLink(clean, content, g, "another room")...)
		}
	case parts[0] == "modes" && len(parts) == 3 && parts[2] == ".keep":
		// an empty mode
	default:
		problems = append(problems, clean+": files must be under events/, scenes/, modes/<mode>/{events,enter}/ or rooms/<room>/")
	}
	return problems
}

func (a *Assistant) validateLua(clean, content string, known map[string]bool) []string {
	var problems []string
	L := lua.NewState(lua.Options{SkipOpenLibs: true})
	if _, err := L.LoadString(content); err != nil {
		problems = append(problems, fmt.Sprintf("%s: Lua syntax error: %v", clean, err))
	}
	L.Close()
	for _, m := range deviceRef.FindAllStringSubmatch(content, -1) {
		if !known[m[1]] {
			problems = append(problems, fmt.Sprintf("%s: unknown device id %q", clean, m[1]))
		}
	}
	return problems
}

// validateLink checks a link file: one relative path to an existing (or
// generated) scene, mode, script or room.
func (a *Assistant) validateLink(clean, content string, g generated, want string) []string {
	line := strings.TrimSpace(strings.ReplaceAll(content, `\`, "/"))
	if line == "" || strings.ContainsAny(line, "\n\r") {
		return []string{clean + ": a link file must hold exactly one relative path"}
	}
	if path.IsAbs(line) {
		return []string{clean + ": link path must be relative"}
	}
	target := path.Clean(path.Join(path.Dir(clean), line))
	if target == ".." || strings.HasPrefix(target, "../") {
		return []string{clean + ": link leaves the config directory"}
	}
	tp := strings.Split(target, "/")
	ok := false
	if strings.HasPrefix(clean, "rooms/") {
		ok = len(tp) == 2 && tp[0] == "rooms" && a.exists(target, g, true)
	} else {
		switch {
		case len(tp) == 2 && tp[0] == "scenes" && strings.HasSuffix(target, ".yaml"):
			ok = a.exists(target, g, false)
		case len(tp) == 2 && tp[0] == "modes":
			ok = a.exists(target, g, true)
		case strings.HasSuffix(target, ".lua"):
			ok = a.exists(target, g, false)
		}
	}
	if !ok {
		return []string{fmt.Sprintf("%s: link target %s must be an existing %s", clean, target, want)}
	}
	return nil
}

// exists reports whether rel exists on disk or is created by g.
func (a *Assistant) exists(rel string, g generated, dir bool) bool {
	if fi, err := os.Stat(filepath.Join(a.configPath, filepath.FromSlash(rel))); err == nil && fi.IsDir() == dir {
		return true
	}
	for _, f := range g.Files {
		c, err := a.cleanPath(f.Path)
		if err != nil {
			continue
		}
		if (!dir && c == rel) || (dir && strings.HasPrefix(c, rel+"/")) {
			return true
		}
	}
	return false
}

func listDirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}
