package devices

import (
	"testing"
	"time"

	"homescript-server/internal/types"
)

func TestUpdateStatePreviousAndReload(t *testing.T) {
	m := New(nil, []*types.Device{{ID: "lamp"}, {ID: "sensor"}})

	var notified []string
	m.OnStateChange(func(id string, state map[string]interface{}) { notified = append(notified, id) })

	if prev := m.UpdateState("lamp", map[string]interface{}{"state": "ON"}); len(prev) != 0 {
		t.Fatalf("first update previous = %v", prev)
	}
	prev := m.UpdateState("lamp", map[string]interface{}{"state": "OFF", "brightness": 10.0})
	if prev["state"] != "ON" {
		t.Fatalf("previous = %v", prev)
	}
	if _, ok := prev["brightness"]; ok {
		t.Fatal("new attribute must not have a previous value")
	}
	m.UpdateState("sensor", map[string]interface{}{"temperature": 21.5})
	if m.UpdateState("unknown", map[string]interface{}{"x": 1}) != nil || len(notified) != 3 {
		t.Fatalf("notified = %v", notified)
	}
	if n := len(m.History().Query("sensor", "temperature", 0, time.Now())); n != 1 {
		t.Fatalf("history points = %d", n)
	}

	added, removed := m.Reload([]*types.Device{{ID: "lamp", Name: "Lamp 2"}, {ID: "plug"}})
	if added != 1 || removed != 1 {
		t.Fatalf("added=%d removed=%d", added, removed)
	}
	if st, _ := m.Get("lamp"); st["state"] != "OFF" {
		t.Errorf("lamp state lost on reload: %v", st)
	}
	if _, err := m.Get("sensor"); err == nil {
		t.Error("removed device still present")
	}
	if len(m.History().Attributes("sensor")) != 0 {
		t.Error("history of removed device kept")
	}
	if d, _ := m.GetDevice("lamp"); d == nil || d.Name != "Lamp 2" {
		t.Errorf("device definition not updated: %+v", d)
	}
}

func TestManualOverrideDurations(t *testing.T) {
	m := New(nil, []*types.Device{
		{ID: "lamp", MQTT: types.MQTTConfig{CommandTopic: "z/lamp/set"}},
		{ID: "fan", ManualOverride: "2h", MQTT: types.MQTTConfig{CommandTopic: "z/fan/set"}},
		{ID: "heater", ManualOverride: "off", MQTT: types.MQTTConfig{CommandTopic: "z/h/set"}},
		{ID: "sensor"},
	})
	m.SetManualDefault(30 * time.Minute)
	now := time.Now()

	if u := m.MarkManual("lamp", now); !u.Equal(now.Add(30 * time.Minute)) {
		t.Errorf("lamp until %v", u)
	}
	if u := m.MarkManual("fan", now); !u.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("fan until %v", u)
	}
	if u := m.MarkManual("heater", now); !u.IsZero() {
		t.Errorf("heater override should be disabled, got %v", u)
	}
	if _, ok := m.ManualUntil("lamp"); !ok {
		t.Error("lamp override not active")
	}
	m.ReleaseManual("lamp")
	if _, ok := m.ManualUntil("lamp"); ok {
		t.Error("release did not work")
	}
	m.MarkManual("lamp", now.Add(-time.Hour)) // expired
	if _, ok := m.ManualUntil("lamp"); ok {
		t.Error("expired override still active")
	}
	if !m.Controllable("lamp") || m.Controllable("sensor") {
		t.Error("controllable")
	}
}
