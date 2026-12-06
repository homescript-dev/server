package executor

import (
	"fmt"
	"time"

	"homescript-server/internal/history"
	"homescript-server/internal/logger"
	"homescript-server/internal/types"

	lua "github.com/yuin/gopher-lua"
)

// historyProvider is implemented by devices.Manager.
type historyProvider interface {
	History() *history.Store
}

type waiterScheduler interface {
	AddWaiter(id, device string, cond map[string]interface{}, timeout time.Duration, onMatch, onTimeout *lua.LFunction, L *lua.LState) error
}

type persistentScheduler interface {
	SchedulePersistent(spec types.TimerSpec) error
}

func (e *Executor) historyStore() *history.Store {
	if hp, ok := e.deviceManager.(historyProvider); ok {
		return hp.History()
	}
	return nil
}

// optSeconds reads an optional seconds argument.
func optSeconds(L *lua.LState, n int, def float64) time.Duration {
	return secondsToDuration(lua.LNumber(L.OptNumber(n, lua.LNumber(def))))
}

func (e *Executor) statsTable(L *lua.LState, st history.Stats) *lua.LTable {
	t := L.NewTable()
	t.RawSetString("count", lua.LNumber(st.Count))
	t.RawSetString("first", lua.LNumber(st.First))
	t.RawSetString("last", lua.LNumber(st.Last))
	t.RawSetString("min", lua.LNumber(st.Min))
	t.RawSetString("max", lua.LNumber(st.Max))
	t.RawSetString("avg", lua.LNumber(st.Avg))
	t.RawSetString("delta", lua.LNumber(st.Delta))
	t.RawSetString("rate_per_min", lua.LNumber(st.RatePerMin))
	t.RawSetString("trend", lua.LString(st.Trend))
	t.RawSetString("since", lua.LNumber(st.Since.Unix()))
	t.RawSetString("until", lua.LNumber(st.Until.Unix()))
	return t
}

// device.history(id, attr, [seconds=3600]) -> { {t=unix, v=number}, ... }
func (e *Executor) deviceHistory(L *lua.LState) int {
	id, attr := L.CheckString(1), L.CheckString(2)
	window := optSeconds(L, 3, 3600)

	out := L.NewTable()
	if store := e.historyStore(); store != nil {
		for i, p := range store.Query(id, attr, window, time.Now()) {
			pt := L.NewTable()
			pt.RawSetString("t", lua.LNumber(float64(p.T.UnixNano())/1e9))
			pt.RawSetString("v", lua.LNumber(p.V))
			out.RawSetInt(i+1, pt)
		}
	}
	L.Push(out)
	return 1
}

// device.stats(id, attr, [seconds=3600]) -> {count, min, max, avg, delta, rate_per_min, trend, ...} | nil
func (e *Executor) deviceStats(L *lua.LState) int {
	id, attr := L.CheckString(1), L.CheckString(2)
	window := optSeconds(L, 3, 3600)

	store := e.historyStore()
	if store == nil {
		L.Push(lua.LNil)
		return 1
	}
	st, ok := history.Compute(store.Query(id, attr, window, time.Now()))
	if !ok {
		L.Push(lua.LNil)
		return 1
	}
	L.Push(e.statsTable(L, st))
	return 1
}

// device.trend(id, attr, [seconds=900], [min_change]) -> "rising"|"falling"|"stable", rate_per_min
// Returns nil when there is no data.
func (e *Executor) deviceTrend(L *lua.LState) int {
	id, attr := L.CheckString(1), L.CheckString(2)
	window := optSeconds(L, 3, 900)

	store := e.historyStore()
	if store == nil {
		L.Push(lua.LNil)
		return 1
	}
	st, ok := history.Compute(store.Query(id, attr, window, time.Now()))
	if !ok {
		L.Push(lua.LNil)
		return 1
	}
	minChange := history.DefaultMinChange(st)
	if L.GetTop() >= 4 {
		minChange = float64(L.CheckNumber(4))
	}
	L.Push(lua.LString(history.Trend(st, minChange)))
	L.Push(lua.LNumber(st.RatePerMin))
	return 2
}

// device.wait(id, {attr = value | {gt=, gte=, lt=, lte=, eq=, ne=}}, timeout_seconds, on_match, [on_timeout]) -> wait_id
// Non-blocking: on_match runs as soon as the device state matches (or
// immediately if it already does); on_timeout runs if it does not in time.
func (e *Executor) deviceWait(L *lua.LState) int {
	id := L.CheckString(1)
	condTable := L.CheckTable(2)
	timeout := secondsToDuration(L.CheckNumber(3))
	onMatch := L.CheckFunction(4)
	var onTimeout *lua.LFunction
	if L.GetTop() >= 5 && L.Get(5) != lua.LNil {
		onTimeout = L.CheckFunction(5)
	}

	cond, ok := e.fromLuaValue(condTable).(map[string]interface{})
	if !ok {
		L.ArgError(2, "condition table with attribute keys expected")
		return 0
	}

	sched, ok := e.scheduler.(waiterScheduler)
	if !ok {
		logger.Warn("[LUA] Scheduler not available for device.wait")
		L.Push(lua.LNil)
		return 1
	}

	waitID := fmt.Sprintf("wait_%d", time.Now().UnixNano())
	if !e.AcquireStateReference(L) {
		L.Push(lua.LNil)
		return 1
	}
	if err := sched.AddWaiter(waitID, id, cond, timeout, onMatch, onTimeout, L); err != nil {
		e.ReleaseStateReference(L)
		L.ArgError(2, err.Error())
		return 0
	}
	L.Push(lua.LString(waitID))
	return 1
}

// timer.schedule{id=, script=, data=, after=|at=|daily=|every=, catch_up=true} -> id | nil, err
// Persistent timer: survives restarts and runs a script file (relative to
// the config directory) with event.source == "timer".
func (e *Executor) timerSchedule(L *lua.LState) int {
	t := L.CheckTable(1)
	str := func(k string) string { return lua.LVAsString(t.RawGetString(k)) }
	num := func(k string) float64 {
		if n, ok := t.RawGetString(k).(lua.LNumber); ok {
			return float64(n)
		}
		return 0
	}

	spec := types.TimerSpec{
		ID:      str("id"),
		Script:  str("script"),
		After:   secondsToDuration(lua.LNumber(num("after"))),
		At:      str("at"),
		Daily:   str("daily"),
		Every:   secondsToDuration(lua.LNumber(num("every"))),
		CatchUp: t.RawGetString("catch_up") != lua.LFalse,
	}
	if data, ok := e.fromLuaValue(t.RawGetString("data")).(map[string]interface{}); ok {
		spec.Data = data
	}

	sched, ok := e.scheduler.(persistentScheduler)
	if !ok {
		L.Push(lua.LNil)
		L.Push(lua.LString("persistent timers not available"))
		return 2
	}
	if err := sched.SchedulePersistent(spec); err != nil {
		L.Push(lua.LNil)
		L.Push(lua.LString(err.Error()))
		return 2
	}
	L.Push(lua.LString(spec.ID))
	return 1
}

// timer.debounce(key, seconds, fn) -> id
// Runs fn once calls stop for `seconds`: each call restarts the delay.
func (e *Executor) timerDebounce(L *lua.LState) int {
	key := L.CheckString(1)
	delay := secondsToDuration(L.CheckNumber(2))
	fn := L.CheckFunction(3)

	sched, ok := e.scheduler.(timerScheduler)
	if !ok {
		L.Push(lua.LNil)
		return 1
	}
	if !e.AcquireStateReference(L) {
		L.Push(lua.LNil)
		return 1
	}
	id := "debounce:" + key
	// Re-adding with the same id replaces (and releases) the pending timer.
	sched.AddTimerCallback(id, time.Now().Add(delay), fn, L)
	L.Push(lua.LString(id))
	return 1
}

// timer.throttle(key, seconds) -> true if the action may run now
// (at most once per `seconds` for the key, across all scripts).
func (e *Executor) timerThrottle(L *lua.LState) int {
	key := L.CheckString(1)
	period := secondsToDuration(L.CheckNumber(2))
	now := time.Now()

	e.throttleMu.Lock()
	defer e.throttleMu.Unlock()

	if until, ok := e.throttle[key]; ok && now.Before(until) {
		L.Push(lua.LFalse)
		return 1
	}
	e.throttle[key] = now.Add(period)
	if len(e.throttle) > 1000 {
		for k, until := range e.throttle {
			if now.After(until) {
				delete(e.throttle, k)
			}
		}
	}
	L.Push(lua.LTrue)
	return 1
}

// scene.apply(name) -> true | false, err
func (e *Executor) sceneApply(L *lua.LState) int {
	name := L.CheckString(1)
	if e.scenes == nil || e.deviceManager == nil {
		L.Push(lua.LFalse)
		L.Push(lua.LString("scenes not available"))
		return 2
	}
	eventID, _ := luaOrigin(L)
	if e.home != nil {
		script := ""
		if v, ok := L.GetGlobal("SCRIPT_PATH").(lua.LString); ok {
			script = e.relScript(string(v))
		}
		return pushResult(L, e.home.ApplySceneFrom(eventID, script, name))
	}
	set := func(id string, attrs map[string]interface{}) error {
		if e.recorder != nil {
			e.recorder.RecordCommand(eventID, "scene:"+name, "", id, attrs)
		}
		return e.deviceManager.Set(id, attrs)
	}
	if err := e.scenes.Apply(name, set); err != nil {
		logger.Error("[LUA] scene.apply: %v", err)
		L.Push(lua.LFalse)
		L.Push(lua.LString(err.Error()))
		return 2
	}
	L.Push(lua.LTrue)
	return 1
}

// scene.list() -> { "name", ... }
func (e *Executor) sceneList(L *lua.LState) int {
	t := L.NewTable()
	if e.scenes != nil {
		for i, n := range e.scenes.List() {
			t.RawSetInt(i+1, lua.LString(n))
		}
	}
	L.Push(t)
	return 1
}

// scene.capture(name, {device ids}, [{attributes}]) -> true | false, err
func (e *Executor) sceneCapture(L *lua.LState) int {
	name := L.CheckString(1)
	ids := luaStrings(L.CheckTable(2))
	var attrs []string
	if L.GetTop() >= 3 {
		attrs = luaStrings(L.CheckTable(3))
	}
	if e.scenes == nil || e.deviceManager == nil {
		L.Push(lua.LFalse)
		L.Push(lua.LString("scenes not available"))
		return 2
	}
	if _, err := e.scenes.Capture(name, ids, attrs, e.deviceManager.Get); err != nil {
		L.Push(lua.LFalse)
		L.Push(lua.LString(err.Error()))
		return 2
	}
	L.Push(lua.LTrue)
	return 1
}

func luaStrings(t *lua.LTable) []string {
	var out []string
	for i := 1; i <= t.Len(); i++ {
		out = append(out, lua.LVAsString(t.RawGetInt(i)))
	}
	return out
}

// state.hysteresis(key, value, low, high) -> on, changed
// on becomes true when value >= high and false when value <= low; between
// them it keeps the previous state. The state is stored (survives restarts).
func (e *Executor) stateHysteresis(L *lua.LState) int {
	key := L.CheckString(1)
	v, ok := history.Numeric(e.fromLuaValue(L.Get(2)))
	if !ok {
		L.ArgError(2, "number expected")
		return 0
	}
	low, high := float64(L.CheckNumber(3)), float64(L.CheckNumber(4))
	if low > high {
		L.ArgError(3, "low must not be greater than high")
		return 0
	}

	e.hysteresisMu.Lock()
	defer e.hysteresisMu.Unlock()

	storeKey := "hysteresis:" + key
	prev, havePrev := false, false
	if stored, err := e.storage.Get(storeKey); err == nil {
		prev, havePrev = stored.(bool)
	}
	on := history.Hysteresis(prev, havePrev, v, low, high)
	if !havePrev || on != prev {
		if err := e.storage.Set(storeKey, on); err != nil {
			logger.Error("[LUA] state.hysteresis: %v", err)
		}
	}
	L.Push(lua.LBool(on))
	L.Push(lua.LBool(havePrev && on != prev))
	return 2
}
