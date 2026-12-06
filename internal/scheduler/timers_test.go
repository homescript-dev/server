package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"homescript-server/internal/events"
	"homescript-server/internal/executor"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
)

type testEnv struct {
	dir   string
	store *storage.Storage
	exec  *executor.Executor
	sched *Scheduler
	stop  func()
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.New(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	exec := executor.New(store, nil, dir)
	sched := New(events.New(dir, nil), Config{})
	exec.SetScheduler(sched)
	sched.SetExecutor(exec)
	sched.Start()

	env := &testEnv{dir: dir, store: store, exec: exec, sched: sched}
	t.Cleanup(func() {
		sched.Stop()
		_ = store.Close()
	})
	return env
}

func (env *testEnv) script(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(env.dir, name)
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (env *testEnv) run(t *testing.T, path string) {
	t.Helper()
	if err := env.exec.Execute(path, &types.Event{Source: "test", Type: "test"}); err != nil {
		t.Fatalf("execute %s: %v", path, err)
	}
}

func (env *testEnv) get(key string) interface{} {
	v, _ := env.store.Get(key)
	return v
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTimerAfterFiresAndReleasesState(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, env.script(t, "a.lua", `
		timer.after(0, "t1", function() state.set("fired", true) end)
	`))

	waitFor(t, "timer callback", func() bool { return env.get("fired") == true })
	waitFor(t, "state release", func() bool { return executor.TrackedStates(env.exec) == 0 })
}

func TestTimerCallbackWaitsForScriptBody(t *testing.T) {
	env := newTestEnv(t)
	// The callback must not run concurrently with the script that created it.
	env.run(t, env.script(t, "a.lua", `
		done = false
		timer.after(0, function() state.set("seen_done", done) end)
		local t0 = os.clock()
		while os.clock() - t0 < 1.5 do end
		done = true
	`))

	waitFor(t, "timer callback", func() bool { return env.get("seen_done") != nil })
	if env.get("seen_done") != true {
		t.Fatal("timer callback ran while the script body was still executing")
	}
}

func TestReplacingTimerReleasesOldState(t *testing.T) {
	env := newTestEnv(t)
	p := env.script(t, "a.lua", `timer.after(3600, "same_id", function() end)`)

	env.run(t, p)
	env.run(t, p)
	env.run(t, p)

	// Only the state owning the latest timer may stay alive.
	waitFor(t, "old states released", func() bool { return executor.TrackedStates(env.exec) == 1 })
	if ids := env.sched.ListTimers(); len(ids) != 1 {
		t.Fatalf("expected 1 timer, got %v", ids)
	}
}

func TestCancelInsideOwnRecurringCallback(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, env.script(t, "a.lua", `
		timer.every(1, "r", function()
			state.set("n", (state.get("n") or 0) + 1)
			timer.cancel("r")
		end)
	`))

	waitFor(t, "first run", func() bool { return env.get("n") != nil })
	waitFor(t, "state release", func() bool { return executor.TrackedStates(env.exec) == 0 })

	time.Sleep(2 * time.Second)
	if n := env.get("n"); n != float64(1) {
		t.Fatalf("callback ran %v times after cancel, want 1", n)
	}
}

func TestDoSiblingsDoesNotRecurse(t *testing.T) {
	env := newTestEnv(t)
	sub := filepath.Join(env.dir, "sib")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	body := `
		local k = "runs_" .. SCRIPT_PATH
		state.set(k, (state.get(k) or 0) + 1)
		DoSiblings()
	`
	a := env.script(t, "sib/a.lua", body)
	b := env.script(t, "sib/b.lua", body)

	env.run(t, a)

	if got := env.get("runs_" + a); got != float64(1) {
		t.Errorf("a.lua ran %v times, want 1", got)
	}
	if got := env.get("runs_" + b); got != float64(1) {
		t.Errorf("b.lua ran %v times, want 1", got)
	}
}

func TestTimeEventDirWithoutHandlerName(t *testing.T) {
	dir := t.TempDir()
	eventDir := filepath.Join(dir, "events", "time", "07_00")
	if err := os.MkdirAll(eventDir, 0755); err != nil {
		t.Fatal(err)
	}
	if hasLuaScripts(eventDir) {
		t.Fatal("empty dir must not have scripts")
	}
	if err := os.WriteFile(filepath.Join(eventDir, "lights.lua"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	if !hasLuaScripts(eventDir) {
		t.Fatal("dir with lights.lua must count as having scripts")
	}
}
