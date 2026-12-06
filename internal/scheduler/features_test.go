package scheduler

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"homescript-server/internal/events"
	"homescript-server/internal/executor"
	"homescript-server/internal/history"
	"homescript-server/internal/scenes"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
)

type fakeDevices struct {
	mu     sync.Mutex
	states map[string]map[string]interface{}
	sets   map[string]map[string]interface{}
	hist   *history.Store
}

func newFakeDevices() *fakeDevices {
	return &fakeDevices{
		states: map[string]map[string]interface{}{},
		sets:   map[string]map[string]interface{}{},
		hist:   history.New(time.Hour, 100),
	}
}

func (f *fakeDevices) Get(id string) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]interface{}{}
	for k, v := range f.states[id] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeDevices) Set(id string, attrs map[string]interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets[id] = attrs
	return nil
}

func (f *fakeDevices) History() *history.Store { return f.hist }

func (f *fakeDevices) update(id string, attrs map[string]interface{}) map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states[id] == nil {
		f.states[id] = map[string]interface{}{}
	}
	for k, v := range attrs {
		f.states[id][k] = v
	}
	out := map[string]interface{}{}
	for k, v := range f.states[id] {
		out[k] = v
	}
	return out
}

type runRecorder struct {
	mu   sync.Mutex
	runs []*types.Event
	path []string
}

func (r *runRecorder) run(script string, e *types.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, e)
	r.path = append(r.path, script)
	return nil
}

func (r *runRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

type featureEnv struct {
	*testEnv
	dev *fakeDevices
	rec *runRecorder
}

// newFeatureEnv builds an environment with fake devices, scenes and
// persistence; dbPath lets a test reopen the same database.
func newFeatureEnv(t *testing.T, dir string) *featureEnv {
	t.Helper()
	store, err := storage.New(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	dev := newFakeDevices()
	rec := &runRecorder{}
	exec := executor.New(store, dev, dir)
	sm := scenes.New(filepath.Join(dir, "scenes"))
	if err := sm.Load(); err != nil {
		t.Fatal(err)
	}
	exec.SetScenes(sm)
	sched := New(events.New(dir, nil), Config{})
	exec.SetScheduler(sched)
	sched.SetExecutor(exec)
	sched.SetPersistence(store, rec.run)
	sched.SetStateGetter(dev.Get)
	sched.Start()

	env := &featureEnv{testEnv: &testEnv{dir: dir, store: store, exec: exec, sched: sched}, dev: dev, rec: rec}
	stopped := false
	env.stop = func() {
		if !stopped {
			stopped = true
			sched.Stop()
			_ = store.Close()
		}
	}
	t.Cleanup(env.stop)
	return env
}

func TestPersistentTimerFiresAndIsDeleted(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	env.run(t, env.script(t, "a.lua", `
		local id, err = timer.schedule{id = "water", script = "events/x/water.lua", after = 0.1, data = {zone = 2}}
		state.set("id", id)
		state.set("err", err)
	`))
	if env.get("id") != "water" {
		t.Fatalf("schedule returned %v, %v", env.get("id"), env.get("err"))
	}
	if recs, _ := env.store.LoadTimers(); len(recs) != 1 {
		t.Fatalf("expected 1 stored timer, got %d", len(recs))
	}

	waitFor(t, "persistent timer run", func() bool { return env.rec.count() == 1 })
	ev := env.rec.runs[0]
	if env.rec.path[0] != "events/x/water.lua" || ev.Source != "timer" || ev.Data["zone"] != float64(2) || ev.Data["timer_id"] != "water" {
		t.Fatalf("unexpected run %s %+v", env.rec.path[0], ev)
	}
	waitFor(t, "stored timer deleted", func() bool {
		recs, _ := env.store.LoadTimers()
		return len(recs) == 0
	})
}

func TestPersistentTimersSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	env := newFeatureEnv(t, dir)
	env.run(t, env.script(t, "a.lua", `
		assert(timer.schedule{id = "later", script = "s.lua", after = 3600})
		assert(timer.schedule{id = "daily", script = "s.lua", daily = "03:00"})
		assert(timer.schedule{id = "poll", script = "s.lua", every = 600})
	`))
	// Missed while stopped: one with catch-up, one without.
	past := time.Now().Add(-time.Hour)
	_ = env.store.SaveTimer(storage.TimerRecord{ID: "missed_catchup", Script: "s.lua", Next: past, CatchUp: true})
	_ = env.store.SaveTimer(storage.TimerRecord{ID: "missed_drop", Script: "s.lua", Next: past})
	_ = env.store.SaveTimer(storage.TimerRecord{ID: "missed_every", Script: "s.lua", Next: past, Interval: time.Minute})
	env.stop()

	env2 := newFeatureEnv(t, dir)
	waitFor(t, "catch-up run", func() bool { return env2.rec.count() == 1 })
	if env2.rec.runs[0].Data["timer_id"] != "missed_catchup" {
		t.Fatalf("unexpected catch-up run %+v", env2.rec.runs[0])
	}

	got := map[string]TimerInfo{}
	for _, ti := range env2.sched.Timers() {
		got[ti.ID] = ti
	}
	for _, id := range []string{"later", "daily", "poll", "missed_every"} {
		ti, ok := got[id]
		if !ok || !ti.Persistent || !ti.Next.After(time.Now()) {
			t.Errorf("timer %s after restart: %+v (present %v)", id, ti, ok)
		}
	}
	for _, id := range []string{"missed_drop", "missed_catchup"} {
		if _, ok := got[id]; ok {
			t.Errorf("timer %s must be gone", id)
		}
	}
	if got["daily"].Kind != "daily" || got["poll"].Kind != "every" {
		t.Errorf("kinds: %+v", got)
	}

	// Cancelling removes it from storage too.
	if !env2.sched.RemoveTimer("poll") {
		t.Fatal("cancel failed")
	}
	recs, _ := env2.store.LoadTimers()
	for _, r := range recs {
		if r.ID == "poll" || r.ID == "missed_drop" {
			t.Errorf("timer %s still stored", r.ID)
		}
	}
}

func TestPersistentTimerValidation(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	env.run(t, env.script(t, "a.lua", `
		local _, e1 = timer.schedule{id = "x", script = "s.lua"}
		local _, e2 = timer.schedule{id = "x", script = "s.lua", after = 1, every = 5}
		local _, e3 = timer.schedule{id = "x", script = "s.lua", daily = "25:00"}
		local _, e4 = timer.schedule{script = "s.lua", after = 1}
		state.set("errs", {e1, e2, e3, e4})
	`))
	errs, _ := env.get("errs").([]interface{})
	if len(errs) != 4 {
		t.Fatalf("expected 4 errors, got %v", env.get("errs"))
	}
}

func TestDeviceWaitMatchAndTimeout(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	env.run(t, env.script(t, "a.lua", `
		device.wait("door", {contact = true}, 10, function() state.set("closed", true) end)
		device.wait("sensor", {temperature = {gte = 25}}, 10, function() state.set("warm", true) end)
		device.wait("lamp", {state = "ON"}, 0.2,
			function() state.set("lamp_on", true) end,
			function() state.set("lamp_timeout", true) end)
	`))

	env.sched.CheckWaiters("sensor", env.dev.update("sensor", map[string]interface{}{"temperature": 24.0}))
	env.sched.CheckWaiters("door", env.dev.update("door", map[string]interface{}{"contact": true}))
	waitFor(t, "door waiter", func() bool { return env.get("closed") == true })
	if env.get("warm") != nil {
		t.Fatal("waiter fired before the condition was met")
	}
	env.sched.CheckWaiters("sensor", env.dev.update("sensor", map[string]interface{}{"temperature": 25.5}))
	waitFor(t, "sensor waiter", func() bool { return env.get("warm") == true })

	waitFor(t, "lamp timeout", func() bool { return env.get("lamp_timeout") == true })
	if env.get("lamp_on") != nil {
		t.Fatal("match callback ran after timeout")
	}
	waitFor(t, "states released", func() bool { return executor.TrackedStates(env.exec) == 0 })
}

func TestDeviceWaitAlreadySatisfied(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	env.dev.update("lamp", map[string]interface{}{"state": "on"})
	env.run(t, env.script(t, "a.lua", `
		device.wait("lamp", {state = "ON"}, 10, function() state.set("now", true) end)
	`))
	waitFor(t, "immediate match", func() bool { return env.get("now") == true })
}

func TestDebounceRunsOnce(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	p := env.script(t, "a.lua", `
		timer.debounce("motion", 0.3, function() state.set("n", (state.get("n") or 0) + 1) end)
	`)
	for i := 0; i < 5; i++ {
		env.run(t, p)
	}
	waitFor(t, "debounced run", func() bool { return env.get("n") != nil })
	time.Sleep(1500 * time.Millisecond)
	if n := env.get("n"); n != float64(1) {
		t.Fatalf("debounced callback ran %v times", n)
	}
	waitFor(t, "states released", func() bool { return executor.TrackedStates(env.exec) == 0 })
}

func TestThrottleAndHysteresis(t *testing.T) {
	env := newFeatureEnv(t, t.TempDir())
	env.run(t, env.script(t, "a.lua", `
		state.set("t1", timer.throttle("notify", 60))
		state.set("t2", timer.throttle("notify", 60))
		state.set("t3", timer.throttle("other", 60))

		local r = {}
		for _, v in ipairs({21, 22.5, 21, 19.5, 21}) do
			local on, changed = state.hysteresis("heater", v, 20, 22)
			table.insert(r, (on and "on" or "off") .. (changed and "!" or ""))
		end
		state.set("h", table.concat(r, ","))
	`))
	if env.get("t1") != true || env.get("t2") != false || env.get("t3") != true {
		t.Errorf("throttle: %v %v %v", env.get("t1"), env.get("t2"), env.get("t3"))
	}
	if h := env.get("h"); h != "off,on!,on,off!,off" {
		t.Errorf("hysteresis sequence = %v", h)
	}
}

func TestScenesAndTrendFromLua(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scenes"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenes", "movie.yaml"), []byte("devices:\n  tv: {state: \"ON\"}\n  lamp: {brightness: 30}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	env := newFeatureEnv(t, dir)
	now := time.Now()
	for i := 0; i < 5; i++ {
		env.dev.hist.Record("sensor", "temperature", 20+float64(i), now.Add(time.Duration(i-5)*time.Minute))
	}
	env.dev.update("lamp", map[string]interface{}{"state": "ON", "brightness": 200.0})

	env.run(t, env.script(t, "a.lua", `
		state.set("applied", scene.apply("movie"))
		state.set("missing", scene.apply("nope"))
		state.set("scenes", table.concat(scene.list(), ","))
		state.set("captured", scene.capture("bright", {"lamp"}))

		local trend, rate = device.trend("sensor", "temperature")
		state.set("trend", trend)
		state.set("rate", rate)
		local st = device.stats("sensor", "temperature", 3600)
		state.set("delta", st.delta)
		state.set("points", #device.history("sensor", "temperature"))
		state.set("nodata", device.trend("sensor", "humidity") == nil)
	`))

	if env.get("applied") != true || env.get("missing") != false {
		t.Errorf("apply: %v %v", env.get("applied"), env.get("missing"))
	}
	if env.dev.sets["tv"]["state"] != "ON" || env.dev.sets["lamp"]["brightness"] != 30 {
		t.Errorf("scene sets: %v", env.dev.sets)
	}
	if env.get("scenes") != "movie" || env.get("captured") != true {
		t.Errorf("scenes=%v captured=%v", env.get("scenes"), env.get("captured"))
	}
	if _, err := os.Stat(filepath.Join(dir, "scenes", "bright.yaml")); err != nil {
		t.Errorf("captured scene not written: %v", err)
	}
	if env.get("trend") != "rising" || env.get("rate") != float64(1) || env.get("delta") != float64(4) {
		t.Errorf("trend=%v rate=%v delta=%v", env.get("trend"), env.get("rate"), env.get("delta"))
	}
	if env.get("points") != float64(5) || env.get("nodata") != true {
		t.Errorf("points=%v nodata=%v", env.get("points"), env.get("nodata"))
	}
}
