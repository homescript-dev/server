package home

import (
	"path/filepath"
	"testing"
	"time"

	"homescript-server/internal/executor"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
)

type luaDevices struct{ *fakeDevices }

func (d luaDevices) Get(id string) (map[string]interface{}, error) { return map[string]interface{}{}, nil }
func (d luaDevices) ReleaseManual(id string)                       { delete(d.manual, id) }

func TestLuaHomeAPI(t *testing.T) {
	h, dev, _, _ := setup(t)
	root := filepath.Dir(h.Scenes.Dir())
	store, err := storage.New(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ld := luaDevices{dev}
	h.Devices = ld
	exec := executor.New(store, ld, root)
	exec.SetHome(h, h.Rooms, h.Modes)
	dev.manual["lamp"] = time.Now().Add(time.Hour)

	script := filepath.Join(root, "test.lua")
	mk(t, script, `
		local ok, err = device.set("lamp", {state = "OFF"})
		state.set("blocked", ok == false and err ~= nil)
		local manual = device.manual("lamp")
		state.set("manual", manual)
		state.set("forced", device.set("lamp", {state = "OFF"}, {force = true}))
		device.release("lamp")
		state.set("released", device.manual("lamp") == false)

		local sent, skipped = room.off("kitchen")
		state.set("room", sent .. "/" .. skipped)
		state.set("rooms", table.concat(room.list(), ","))
		state.set("kitchen", table.concat(room.devices("kitchen"), ","))

		state.set("mode_set", mode.set("night"))
		state.set("mode", mode.get())
		state.set("modes", table.concat(mode.list(), ","))
	`)
	if err := exec.Execute(script, &types.Event{Source: "test", Type: "test"}); err != nil {
		t.Fatal(err)
	}
	get := func(k string) interface{} { v, _ := store.Get(k); return v }
	checks := map[string]interface{}{
		"blocked": true, "manual": true, "forced": true, "released": true,
		"room": "2/0", "rooms": "kitchen", "kitchen": "kettle,lamp",
		"mode_set": true, "mode": "night", "modes": "night",
	}
	for k, want := range checks {
		if got := get(k); got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
}
