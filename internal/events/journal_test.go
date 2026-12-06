package events

import (
	"testing"
	"time"

	"homescript-server/internal/types"
)

func TestTraceChain(t *testing.T) {
	j := NewJournal(100)
	now := time.Now()

	// motion sensor → motion script turns the lamp on (from a timer callback)
	motion := &types.Event{Source: "device", Type: "state_change", Device: "motion", Attribute: "occupancy",
		Data: map[string]interface{}{"occupancy": true}, Changed: true, Timestamp: now}
	j.Add(motion, []string{"events/device/motion/occupancy/on.lua"})
	j.RecordCommand(motion.ID, "events/device/motion/occupancy/on.lua", "t1", "lamp", map[string]interface{}{"state": "ON"})
	j.RecordCommand(0, "console", "", "plug", map[string]interface{}{"state": "TOGGLE"})

	if j.Attribute("lamp", "state", "OFF", now) != nil {
		t.Fatal("OFF must not match an ON command")
	}
	if j.Attribute("lamp", "brightness", 10.0, now) != nil {
		t.Fatal("attribute not in command must not match")
	}
	if j.Attribute("lamp", "state", "ON", now.Add(AttributionWindow+time.Second)) != nil {
		t.Fatal("stale command matched")
	}
	cmd := j.Attribute("lamp", "state", "on", now)
	if cmd == nil || cmd.EventID != motion.ID || cmd.Timer != "t1" {
		t.Fatalf("attribution = %+v", cmd)
	}
	if c := j.Attribute("plug", "state", "OFF", now); c == nil || c.Script != "console" {
		t.Fatalf("toggle attribution = %+v", c)
	}

	lamp := &types.Event{Source: "device", Type: "state_change", Device: "lamp", Attribute: "state",
		Data: map[string]interface{}{"state": "ON"}, Previous: "OFF", Changed: true, Timestamp: now,
		CauseID: cmd.EventID, CauseCommand: cmd.Seq, CauseScript: cmd.Script}
	j.Add(lamp, nil)

	tr, ok := j.Trace(lamp.ID)
	if !ok || len(tr.Chain) != 2 {
		t.Fatalf("trace = %+v", tr)
	}
	if tr.Chain[0].Command == nil || tr.Chain[0].Command.Timer != "t1" || tr.Chain[1].Event.Device != "motion" || tr.Chain[1].Command != nil {
		t.Fatalf("chain = %+v", tr.Chain)
	}

	up, _ := j.Trace(motion.ID)
	if len(up.Commands) != 1 || len(up.Effects) != 1 || up.Effects[0].Device != "lamp" {
		t.Fatalf("effects of motion = %+v", up)
	}

	last, ok := j.LastChange("lamp", "")
	if !ok || last.Seq != lamp.ID {
		t.Fatalf("last change = %+v", last)
	}
	if _, ok := j.Trace(999); ok {
		t.Fatal("unknown event traced")
	}
}
