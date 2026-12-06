package executor

import (
	"time"

	"homescript-server/internal/logger"

	lua "github.com/yuin/gopher-lua"
)

// HomeAPI is implemented by home.Home (primitive signatures avoid an
// import cycle). With it, device commands from scripts respect the manual
// override and rooms/modes are available.
type HomeAPI interface {
	SetDevice(eventID uint64, script, timer string, force bool, id string, attrs map[string]interface{}) error
	ApplySceneFrom(eventID uint64, script, name string) error
	RoomSetFrom(eventID uint64, script string, force bool, room string, attrs map[string]interface{}) (sent, skipped int, err error)
	ModeSetFrom(eventID uint64, script, name string) error
}

// RoomsAPI and ModesAPI are the read side (rooms.Rooms, modes.Manager).
type RoomsAPI interface {
	List() []string
	Devices(name string) ([]string, error)
}

type ModesAPI interface {
	List() []string
	Current() string
}

type manualAPI interface {
	ManualUntil(id string) (time.Time, bool)
	ReleaseManual(id string)
}

// SetHome enables home routing, rooms and modes. Call before scripts run.
func (e *Executor) SetHome(h HomeAPI, r RoomsAPI, m ModesAPI) {
	e.home, e.rooms, e.modes = h, r, m
}

// luaOrigin returns the event id and timer of the running script.
func luaOrigin(L *lua.LState) (eventID uint64, timer string) {
	if ev, ok := L.GetGlobal("event").(*lua.LTable); ok {
		if n, ok := ev.RawGetString("id").(lua.LNumber); ok {
			eventID = uint64(n)
		}
	}
	if v, ok := L.GetGlobal(traceTimerGlobal).(lua.LString); ok {
		timer = string(v)
	}
	return
}

// optForce reads {force = true} from argument n.
func optForce(L *lua.LState, n int) bool {
	if t, ok := L.Get(n).(*lua.LTable); ok {
		return lua.LVAsBool(t.RawGetString("force"))
	}
	return false
}

func pushResult(L *lua.LState, err error) int {
	if err != nil {
		L.Push(lua.LFalse)
		L.Push(lua.LString(err.Error()))
		return 2
	}
	L.Push(lua.LTrue)
	return 1
}

// device.manual(id) -> true, until_unix | false
func (e *Executor) deviceManual(L *lua.LState) int {
	id := L.CheckString(1)
	if m, ok := e.deviceManager.(manualAPI); ok {
		if until, active := m.ManualUntil(id); active {
			L.Push(lua.LTrue)
			L.Push(lua.LNumber(until.Unix()))
			return 2
		}
	}
	L.Push(lua.LFalse)
	return 1
}

// device.release(id) ends a manual override.
func (e *Executor) deviceRelease(L *lua.LState) int {
	if m, ok := e.deviceManager.(manualAPI); ok {
		m.ReleaseManual(L.CheckString(1))
	}
	return 0
}

func (e *Executor) registerHomeAPI(L *lua.LState, script string) {
	room := L.NewTable()
	L.SetField(room, "list", L.NewFunction(func(L *lua.LState) int {
		t := L.NewTable()
		if e.rooms != nil {
			for i, n := range e.rooms.List() {
				t.RawSetInt(i+1, lua.LString(n))
			}
		}
		L.Push(t)
		return 1
	}))
	L.SetField(room, "devices", L.NewFunction(func(L *lua.LState) int {
		if e.rooms == nil {
			L.Push(lua.LNil)
			return 1
		}
		ids, err := e.rooms.Devices(L.CheckString(1))
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		t := L.NewTable()
		for i, id := range ids {
			t.RawSetInt(i+1, lua.LString(id))
		}
		L.Push(t)
		return 1
	}))
	roomSet := func(L *lua.LState, name string, attrs map[string]interface{}, force bool) int {
		if e.home == nil {
			return pushResult(L, errNoHome)
		}
		eventID, _ := luaOrigin(L)
		sent, skipped, err := e.home.RoomSetFrom(eventID, script, force, name, attrs)
		if err != nil {
			logger.Error("[LUA] room %s: %v", name, err)
		}
		L.Push(lua.LNumber(sent))
		L.Push(lua.LNumber(skipped))
		return 2
	}
	L.SetField(room, "set", L.NewFunction(func(L *lua.LState) int {
		name := L.CheckString(1)
		attrs, _ := e.fromLuaValue(L.CheckTable(2)).(map[string]interface{})
		return roomSet(L, name, attrs, optForce(L, 3))
	}))
	L.SetField(room, "on", L.NewFunction(func(L *lua.LState) int {
		return roomSet(L, L.CheckString(1), map[string]interface{}{"state": "ON"}, optForce(L, 2))
	}))
	L.SetField(room, "off", L.NewFunction(func(L *lua.LState) int {
		return roomSet(L, L.CheckString(1), map[string]interface{}{"state": "OFF"}, optForce(L, 2))
	}))
	L.SetGlobal("room", room)

	mode := L.NewTable()
	L.SetField(mode, "get", L.NewFunction(func(L *lua.LState) int {
		if e.modes == nil || e.modes.Current() == "" {
			L.Push(lua.LNil)
			return 1
		}
		L.Push(lua.LString(e.modes.Current()))
		return 1
	}))
	L.SetField(mode, "list", L.NewFunction(func(L *lua.LState) int {
		t := L.NewTable()
		if e.modes != nil {
			for i, n := range e.modes.List() {
				t.RawSetInt(i+1, lua.LString(n))
			}
		}
		L.Push(t)
		return 1
	}))
	L.SetField(mode, "set", L.NewFunction(func(L *lua.LState) int {
		if e.home == nil {
			return pushResult(L, errNoHome)
		}
		eventID, _ := luaOrigin(L)
		return pushResult(L, e.home.ModeSetFrom(eventID, script, L.CheckString(1)))
	}))
	L.SetGlobal("mode", mode)
}
