package scenes

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadApplyCapture(t *testing.T) {
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "evening.yaml"), []byte(`
description: Evening light
devices:
  lamp:
    state: "ON"
    brightness: 120
  tv:
    state: "OFF"
`), 0644)
	if err != nil {
		t.Fatal(err)
	}

	m := New(dir)
	if err := m.Load(); err != nil {
		t.Fatal(err)
	}
	if got := m.List(); !reflect.DeepEqual(got, []string{"evening"}) {
		t.Fatalf("list = %v", got)
	}

	applied := map[string]map[string]interface{}{}
	if err := m.Apply("evening", func(id string, a map[string]interface{}) error {
		applied[id] = a
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if applied["lamp"]["brightness"] != 120 || applied["tv"]["state"] != "OFF" {
		t.Fatalf("applied = %v", applied)
	}

	states := map[string]map[string]interface{}{
		"lamp": {"state": "OFF", "brightness": 10.0, "linkquality": 90.0},
	}
	sc, err := m.Capture("night", []string{"lamp"}, nil, func(id string) (map[string]interface{}, error) {
		return states[id], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sc.Devices["lamp"]["linkquality"]; ok {
		t.Error("non-settable attribute captured")
	}

	m2 := New(dir)
	if err := m2.Load(); err != nil {
		t.Fatal(err)
	}
	if got := m2.List(); !reflect.DeepEqual(got, []string{"evening", "night"}) {
		t.Fatalf("after capture list = %v", got)
	}

	if _, err := m.Capture("../x", []string{"lamp"}, nil, nil); err == nil {
		t.Error("invalid name accepted")
	}
}
