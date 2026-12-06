package home

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"homescript-server/internal/events"
	"homescript-server/internal/modes"
	"homescript-server/internal/rooms"
	"homescript-server/internal/scenes"
	"homescript-server/internal/types"
)

type fakeDevices struct {
	mu     sync.Mutex
	sent   map[string]map[string]interface{}
	manual map[string]time.Time
}

func (f *fakeDevices) Set(id string, attrs map[string]interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[id] = attrs
	return nil
}

func (f *fakeDevices) ManualUntil(id string) (time.Time, bool) {
	u, ok := f.manual[id]
	return u, ok
}

func (f *fakeDevices) got(id string) map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[id]
}

func mk(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Home, *fakeDevices, []*types.Event, *[]string) {
	root := t.TempDir()
	mk(t, filepath.Join(root, "scenes", "evening.yaml"), "devices:\n  lamp: {state: \"ON\"}\n  tv: {state: \"OFF\"}\n")
	mk(t, filepath.Join(root, "rooms", "kitchen", "lamp"), "")
	mk(t, filepath.Join(root, "rooms", "kitchen", "kettle"), "")
	mk(t, filepath.Join(root, "modes", "night", "enter", "10-evening"), "../../../scenes/evening.yaml")
	mk(t, filepath.Join(root, "modes", "night", "enter", "20-log.lua"), "log.info('night')")

	sm := scenes.New(filepath.Join(root, "scenes"))
	if err := sm.Load(); err != nil {
		t.Fatal(err)
	}
	dev := &fakeDevices{sent: map[string]map[string]interface{}{}, manual: map[string]time.Time{}}
	var routed []*types.Event
	var ran []string
	j := events.NewJournal(100)
	h := &Home{
		Devices: dev, Scenes: sm, Modes: modes.New(root), Rooms: rooms.New(root), Journal: j,
		RunScript: func(rel string, e *types.Event) error { ran = append(ran, rel); return nil },
		Route:     func(e *types.Event) { j.Add(e, nil); routed = append(routed, e) },
	}
	return h, dev, routed, &ran
}

func TestManualOverride(t *testing.T) {
	h, dev, _, _ := setup(t)
	dev.manual["lamp"] = time.Now().Add(10 * time.Minute)

	err := h.Set(Origin{Script: "events/x.lua"}, "lamp", map[string]interface{}{"state": "OFF"})
	if !errors.Is(err, ErrManual) || dev.got("lamp") != nil {
		t.Fatalf("automation not blocked: %v %v", err, dev.got("lamp"))
	}
	if err := h.Set(Origin{Script: "events/x.lua", Force: true}, "lamp", map[string]interface{}{"state": "OFF"}); err != nil || dev.got("lamp")["state"] != "OFF" {
		t.Fatalf("force failed: %v", err)
	}
	if err := h.Set(Origin{Script: "console", Human: true}, "lamp", map[string]interface{}{"state": "ON"}); err != nil || dev.got("lamp")["state"] != "ON" {
		t.Fatalf("human failed: %v", err)
	}

	// Scenes skip the overridden device but still apply the rest.
	dev.sent = map[string]map[string]interface{}{}
	if err := h.ApplyScene(Origin{Script: "events/y.lua"}, "evening"); err != nil {
		t.Fatal(err)
	}
	if dev.got("lamp") != nil || dev.got("tv")["state"] != "OFF" {
		t.Fatalf("scene sent %v", dev.sent)
	}

	// The skipped command is in the journal, and is never used for attribution.
	if c := h.Journal.Attribute("lamp", "state", "ON", time.Now()); c == nil || c.Skipped != "" || c.Script != "console" {
		t.Errorf("attribution = %+v, want the console command", c)
	}
}

func TestRoomsAndModes(t *testing.T) {
	h, dev, _, ran := setup(t)
	dev.manual["kettle"] = time.Now().Add(time.Minute)

	sent, skipped, err := h.RoomSet(Origin{Script: "s.lua"}, "kitchen", map[string]interface{}{"state": "OFF"})
	if err != nil || sent != 1 || skipped != 1 || dev.got("lamp")["state"] != "OFF" {
		t.Fatalf("room: %d %d %v", sent, skipped, err)
	}

	dev.sent = map[string]map[string]interface{}{}
	dev.manual["lamp"] = time.Now().Add(time.Minute) // a person switching the mode overrides it
	if err := h.SetMode(Origin{Script: "console", Human: true}, "night"); err != nil {
		t.Fatal(err)
	}
	if h.Modes.Current() != "night" {
		t.Fatal("mode not set")
	}
	if dev.got("lamp")["state"] != "ON" || dev.got("tv")["state"] != "OFF" {
		t.Fatalf("enter scene not applied: %v", dev.sent)
	}
	if len(*ran) != 1 || (*ran)[0] != "modes/night/enter/20-log.lua" {
		t.Fatalf("enter scripts = %v", *ran)
	}
	if c := h.Journal.Attribute("lamp", "state", "ON", time.Now()); c == nil || c.Human || c.Script != "mode:night → scene:evening" {
		t.Errorf("enter command = %+v, want non-human mode:night → scene:evening", c)
	}
	if err := h.SetMode(Origin{}, "party"); err == nil {
		t.Fatal("unknown mode accepted")
	}
}
