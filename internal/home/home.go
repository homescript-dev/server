// Package home is the single path for device commands from scripts, links,
// scenes, modes, rooms and the console. It records every command for
// tracing and enforces the manual override: after a person changes a
// device by hand, automations leave it alone for a while.
package home

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"homescript-server/internal/events"
	"homescript-server/internal/logger"
	"homescript-server/internal/modes"
	"homescript-server/internal/rooms"
	"homescript-server/internal/scenes"
	"homescript-server/internal/types"
)

// Origin says who sends a command.
type Origin struct {
	EventID uint64 // event being handled (0: none)
	Script  string // script path, "link:<path>", "mode:<name>", "console", ...
	Timer   string // timer callback id, if any
	Human   bool   // on behalf of a person: ignores and refreshes the manual override
	Force   bool   // ignore the manual override (script asked explicitly)
}

// Devices is the device manager surface used here.
type Devices interface {
	Set(id string, attrs map[string]interface{}) error
	ManualUntil(id string) (time.Time, bool)
}

// ErrManual is returned when a command was skipped because of a manual override.
var ErrManual = errors.New("manual override")

// Home routes commands.
type Home struct {
	Devices   Devices
	Scenes    *scenes.Manager
	Modes     *modes.Manager
	Rooms     *rooms.Rooms
	Journal   *events.Journal
	RunScript func(rel string, event *types.Event) error // queue a script
	Route     func(event *types.Event)                   // route an event (mode changes)
}

// Set sends a command unless the device is under manual override and the
// origin is an automation without Force.
func (h *Home) Set(o Origin, id string, attrs map[string]interface{}) error {
	cmd := events.Command{EventID: o.EventID, Script: o.Script, Timer: o.Timer, Device: id, Attrs: attrs, Human: o.Human}
	if !o.Human && !o.Force {
		if until, ok := h.Devices.ManualUntil(id); ok {
			cmd.Skipped = "manual override until " + until.Format("15:04")
			h.record(cmd)
			logger.Info("%s: skipped command from %s (%s)", id, o.Script, cmd.Skipped)
			return fmt.Errorf("%w until %s", ErrManual, until.Format("15:04"))
		}
	}
	h.record(cmd)
	return h.Devices.Set(id, attrs)
}

func (h *Home) record(c events.Command) {
	if h.Journal != nil {
		h.Journal.AddCommand(c)
	}
}

// ApplyScene applies a scene; devices under manual override are skipped
// (that is not an error).
func (h *Home) ApplyScene(o Origin, name string) error {
	if h.Scenes == nil {
		return errors.New("scenes not available")
	}
	o.Script = joinOrigin(o.Script, "scene:"+name)
	return h.Scenes.Apply(name, func(id string, attrs map[string]interface{}) error {
		if err := h.Set(o, id, attrs); err != nil && !errors.Is(err, ErrManual) {
			return err
		}
		return nil
	})
}

// RoomSet sends the same command to every device of a room.
func (h *Home) RoomSet(o Origin, room string, attrs map[string]interface{}) (sent, skipped int, err error) {
	if h.Rooms == nil {
		return 0, 0, errors.New("rooms not available")
	}
	ids, err := h.Rooms.Devices(room)
	if err != nil {
		return 0, 0, err
	}
	o.Script = joinOrigin(o.Script, "room:"+room)
	var errs []error
	for _, id := range ids {
		switch err := h.Set(o, id, attrs); {
		case err == nil:
			sent++
		case errors.Is(err, ErrManual):
			skipped++
		default:
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return sent, skipped, errors.Join(errs...)
}

// SetMode switches the mode, runs modes/<name>/enter and routes a
// "mode" event (events/mode/<name>/ scripts).
func (h *Home) SetMode(o Origin, name string) error {
	if h.Modes == nil {
		return errors.New("modes not available")
	}
	previous, actions, err := h.Modes.Set(name)
	if err != nil {
		return err
	}
	logger.Info("Mode: %s -> %s (by %s)", orNone(previous), name, orNone(o.Script))

	event := &types.Event{
		Source:    "mode",
		Type:      "change",
		Attribute: name,
		Data:      map[string]interface{}{"mode": name, "previous": previous},
		Timestamp: time.Now(),
		CauseID:   o.EventID,
	}
	if h.Route != nil {
		h.Route(event) // assigns event.ID
	}
	// Enter scripts get their own copy: the routed event may be in use.
	enterEvent := *event
	enterEvent.CauseID = event.ID

	// Enter actions are the mode's automation: they don't start a manual
	// override, but when a person switched the mode they apply in full.
	enter := Origin{EventID: event.ID, Script: "mode:" + name, Force: o.Human || o.Force}
	var errs []error
	for _, a := range actions {
		switch {
		case a.Scene != "":
			if err := h.ApplyScene(enter, a.Scene); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", a.Source, err))
			}
		case a.Script != "" && h.RunScript != nil:
			ev := enterEvent
			if err := h.RunScript(a.Script, &ev); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", a.Source, err))
			}
		}
	}
	return errors.Join(errs...)
}

func joinOrigin(base, part string) string {
	if base == "" || strings.HasSuffix(base, part) {
		return part
	}
	return base + " → " + part
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// ---- adapter for the Lua executor (primitive signatures, no import cycle) ----

// SetDevice is Set for scripts.
func (h *Home) SetDevice(eventID uint64, script, timer string, force bool, id string, attrs map[string]interface{}) error {
	return h.Set(Origin{EventID: eventID, Script: script, Timer: timer, Force: force}, id, attrs)
}

// ApplySceneFrom applies a scene for a script.
func (h *Home) ApplySceneFrom(eventID uint64, script, name string) error {
	return h.ApplyScene(Origin{EventID: eventID, Script: script}, name)
}

// RoomSetFrom is RoomSet for scripts.
func (h *Home) RoomSetFrom(eventID uint64, script string, force bool, room string, attrs map[string]interface{}) (int, int, error) {
	return h.RoomSet(Origin{EventID: eventID, Script: script, Force: force}, room, attrs)
}

// ModeSetFrom switches the mode for a script.
func (h *Home) ModeSetFrom(eventID uint64, script, name string) error {
	return h.SetMode(Origin{EventID: eventID, Script: script}, name)
}
