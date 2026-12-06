package executor

import (
	"context"
	"errors"
	"fmt"
	"homescript-server/internal/logger"
	"homescript-server/internal/scenes"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cjoudrey/gluahttp"
	"github.com/nubix-io/gluasocket"
	lua "github.com/yuin/gopher-lua"
)

// maxNesting bounds nested script execution (device.call / DoSiblings).
const maxNesting = 8

// ErrStateClosed is returned when a timer fires for a Lua state that has
// already been closed (e.g. its last timer was cancelled meanwhile).
var ErrStateClosed = errors.New("lua state closed")

// luaStateTracker tracks the lifetime of a Lua state.
//
// A state is referenced once by the script execution that created it and
// once per pending timer created from it. It is closed when the last
// reference is released. All access to the state (script body and timer
// callbacks) happens under mu, so a state is never used concurrently and is
// never closed while in use.
type luaStateTracker struct {
	mu     sync.Mutex // serializes all use of the state
	closed bool       // guarded by mu
	refs   int        // guarded by Executor.trackersMutex
}

// Executor manages Lua script execution
type Executor struct {
	storage       *storage.Storage
	deviceManager DeviceManager
	scheduler     interface{} // Scheduler interface to avoid circular dependency
	scriptTimeout time.Duration
	configPath    string // Base path for config directory
	httpClient    *http.Client
	stateTrackers map[*lua.LState]*luaStateTracker
	trackersMutex sync.Mutex

	scenes *scenes.Manager

	throttleMu sync.Mutex
	throttle   map[string]time.Time // key -> time until which calls are throttled

	hysteresisMu sync.Mutex // serializes read-modify-write of hysteresis state

	recorder CommandRecorder

	home  HomeAPI
	rooms RoomsAPI
	modes ModesAPI
}

var errNoHome = errors.New("not available")

// CommandRecorder records device commands for tracing (events.Journal).
type CommandRecorder interface {
	RecordCommand(eventID uint64, script, timer, device string, attrs map[string]interface{})
}

// SetRecorder enables command tracing. Must be called before any script runs.
func (e *Executor) SetRecorder(r CommandRecorder) {
	e.recorder = r
}

// traceTimerGlobal holds the id of the timer whose callback is running.
const traceTimerGlobal = "__TRACE_TIMER"

// relScript returns a script path relative to the config directory.
func (e *Executor) relScript(path string) string {
	if rel, err := filepath.Rel(e.configPath, path); err == nil {
		return rel
	}
	return path
}

// tracedSet sends a device command on behalf of a script and records it.
func (e *Executor) tracedSet(L *lua.LState, event *types.Event, script, id string, attrs map[string]interface{}, force bool) error {
	if e.home != nil {
		var eventID uint64
		if event != nil {
			eventID = event.ID
		}
		_, timer := luaOrigin(L)
		return e.home.SetDevice(eventID, script, timer, force, id, attrs)
	}
	if e.recorder != nil {
		timer := ""
		if v, ok := L.GetGlobal(traceTimerGlobal).(lua.LString); ok {
			timer = string(v)
		}
		var eventID uint64
		if event != nil {
			eventID = event.ID
		}
		e.recorder.RecordCommand(eventID, script, timer, id, attrs)
	}
	return e.deviceManager.Set(id, attrs)
}

// SetScenes enables the scene API. Must be called before any script runs.
func (e *Executor) SetScenes(m *scenes.Manager) {
	e.scenes = m
}

// DeviceManager interface for device operations
type DeviceManager interface {
	Get(id string) (map[string]interface{}, error)
	Set(id string, attrs map[string]interface{}) error
}

// New creates a new Executor
func New(store *storage.Storage, dm DeviceManager, configPath string) *Executor {
	timeout := 5 * time.Second
	return &Executor{
		storage:       store,
		deviceManager: dm,
		scheduler:     nil,
		scriptTimeout: timeout,
		configPath:    configPath,
		// Bounded so a hanging HTTP call cannot block a worker forever
		// (the Lua timeout is not checked while inside a Go function).
		httpClient:    &http.Client{Timeout: timeout},
		stateTrackers: make(map[*lua.LState]*luaStateTracker),
		throttle:      make(map[string]time.Time),
	}
}

// SetScheduler sets the scheduler reference. Must be called before any
// script runs (i.e. before the worker pool and MQTT routing start).
func (e *Executor) SetScheduler(sched interface{}) {
	e.scheduler = sched
}

// trackState registers a new state with one reference (the creator's).
func (e *Executor) trackState(L *lua.LState) *luaStateTracker {
	e.trackersMutex.Lock()
	defer e.trackersMutex.Unlock()
	t := &luaStateTracker{refs: 1}
	e.stateTrackers[L] = t
	return t
}

// AcquireStateReference adds a reference to a tracked state (one per timer).
func (e *Executor) AcquireStateReference(L *lua.LState) bool {
	e.trackersMutex.Lock()
	defer e.trackersMutex.Unlock()
	t, ok := e.stateTrackers[L]
	if !ok {
		return false
	}
	t.refs++
	logger.Debug("Lua state %p reference count increased to %d", L, t.refs)
	return true
}

// dropReference decrements the reference count. When it reaches zero the
// state is untracked and its tracker returned so the caller can close it.
func (e *Executor) dropReference(L *lua.LState) *luaStateTracker {
	e.trackersMutex.Lock()
	defer e.trackersMutex.Unlock()

	t, ok := e.stateTrackers[L]
	if !ok {
		logger.Warn("Attempting to release non-tracked Lua state %p", L)
		return nil
	}
	t.refs--
	logger.Debug("Lua state %p reference count decreased to %d", L, t.refs)
	if t.refs > 0 {
		return nil
	}
	delete(e.stateTrackers, L)
	return t
}

// closeState closes the state once nobody is using it.
func closeState(L *lua.LState, t *luaStateTracker) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	L.Close()
	logger.Debug("Lua state %p closed", L)
}

// ReleaseStateReference releases a reference (used by the scheduler when a
// timer finishes or is cancelled). It may be called while the state itself
// is executing (timer.cancel from Lua), so closing happens asynchronously
// once the state is idle.
func (e *Executor) ReleaseStateReference(L *lua.LState) {
	if t := e.dropReference(L); t != nil {
		go closeState(L, t)
	}
}

// TrackedStates returns the number of live Lua states (diagnostics/tests).
func TrackedStates(e *Executor) int {
	e.trackersMutex.Lock()
	defer e.trackersMutex.Unlock()
	return len(e.stateTrackers)
}

// Execute runs a Lua script with the given event
func (e *Executor) Execute(scriptPath string, event *types.Event) error {
	return e.execute(context.Background(), nil, scriptPath, event)
}

// execute runs a script in a fresh state. parent bounds the run time of
// nested executions; chain holds the scripts already executing above this one.
func (e *Executor) execute(parent context.Context, chain []string, scriptPath string, event *types.Event) error {
	if len(chain) >= maxNesting {
		return fmt.Errorf("script nesting too deep (%d) at %s", len(chain), scriptPath)
	}
	for _, p := range chain {
		if p == scriptPath {
			return fmt.Errorf("recursive execution of %s", scriptPath)
		}
	}
	chain = append(append([]string(nil), chain...), scriptPath)

	ctx, cancel := context.WithTimeout(parent, e.scriptTimeout)
	defer cancel()

	L := lua.NewState()
	tracker := e.trackState(L)

	// Hold the state lock for the whole script: timers created by this
	// script cannot run their callbacks until the script body is done.
	tracker.mu.Lock()
	defer func() {
		L.RemoveContext()
		tracker.mu.Unlock()
		// Release the creator's reference; timers created by the script
		// keep the state alive until they finish or are cancelled.
		if t := e.dropReference(L); t != nil {
			closeState(L, t)
		}
	}()

	// Set timeout context
	L.SetContext(ctx)

	// Add config/lib to Lua package path for helper libraries
	libPath := filepath.Join(e.configPath, "lib")
	if pkg, ok := L.GetGlobal("package").(*lua.LTable); ok {
		cur := lua.LVAsString(pkg.RawGetString("path"))
		pkg.RawSetString("path", lua.LString(cur+";"+filepath.Join(libPath, "?.lua")+";"+filepath.Join(libPath, "?", "init.lua")))
	}

	// Preload color helpers
	if err := L.DoString(`color = require("color_helpers")`); err != nil {
		logger.Warn("Failed to load color helpers: %v", err)
	}

	// Preload Frigate helpers
	if err := L.DoString(`frigate = require("frigate_helpers")`); err != nil {
		logger.Warn("Failed to load Frigate helpers: %v", err)
	}

	// Load socket library for network operations (HTTP, TCP, UDP)
	gluasocket.Preload(L)
	L.PreloadModule("http", gluahttp.NewHttpModule(e.httpClient).Loader)

	// Set SCRIPT_DIR global variable (directory of current script)
	scriptDir := filepath.Dir(scriptPath)
	L.SetGlobal("SCRIPT_DIR", lua.LString(scriptDir))

	// Set SCRIPT_PATH global variable (full path to current script)
	L.SetGlobal("SCRIPT_PATH", lua.LString(scriptPath))

	// Register API functions
	e.registerAPI(L, event, chain)

	// Register DoSiblings helper
	e.registerDoSiblings(L, scriptPath, event, chain)

	// Execute script
	if err := L.DoFile(scriptPath); err != nil {
		return fmt.Errorf("script execution failed: %w", err)
	}

	return nil
}

// ExecuteCallback runs a Lua callback (timer) in its state.
func (e *Executor) ExecuteCallback(callback *lua.LFunction, L *lua.LState, timerID string) error {
	return e.ExecuteCallbackWithPost(callback, L, timerID, nil)
}

// ExecuteCallbackWithPost runs a Lua callback and an optional post hook
// under the same state lock.
func (e *Executor) ExecuteCallbackWithPost(callback *lua.LFunction, L *lua.LState, timerID string, post func()) error {
	if callback == nil {
		return fmt.Errorf("callback is nil for timer %s", timerID)
	}
	if L == nil {
		return fmt.Errorf("lua state is nil for timer %s", timerID)
	}

	e.trackersMutex.Lock()
	tracker, exists := e.stateTrackers[L]
	e.trackersMutex.Unlock()
	if !exists {
		return fmt.Errorf("timer %s: %w", timerID, ErrStateClosed)
	}

	// Serialize with the script body and other callbacks of this state.
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.closed {
		return fmt.Errorf("timer %s: %w", timerID, ErrStateClosed)
	}

	logger.Debug("Timer %s acquired lock on Lua state %p", timerID, L)

	ctx, cancel := context.WithTimeout(context.Background(), e.scriptTimeout)
	defer cancel()
	L.SetContext(ctx)
	defer L.RemoveContext()

	L.SetGlobal(traceTimerGlobal, lua.LString(timerID))
	defer L.SetGlobal(traceTimerGlobal, lua.LNil)

	err := L.CallByParam(lua.P{
		Fn:      callback,
		NRet:    0,
		Protect: true,
	})

	if post != nil {
		post()
	}

	if err != nil {
		return fmt.Errorf("timer %s callback error: %w", timerID, err)
	}

	logger.Debug("Timer %s released lock on Lua state %p", timerID, L)
	return nil
}

func (e *Executor) registerAPI(L *lua.LState, event *types.Event, chain []string) {
	// Event table
	eventTable := L.NewTable()
	eventTable.RawSetString("source", lua.LString(event.Source))
	eventTable.RawSetString("type", lua.LString(event.Type))
	if event.Device != "" {
		eventTable.RawSetString("device", lua.LString(event.Device))
	}
	if event.Attribute != "" {
		eventTable.RawSetString("attribute", lua.LString(event.Attribute))
	}
	if event.Topic != "" {
		eventTable.RawSetString("topic", lua.LString(event.Topic))
	}
	if event.Source == "device" {
		eventTable.RawSetString("previous", e.toLuaValue(L, event.Previous))
		eventTable.RawSetString("changed", lua.LBool(event.Changed))
	}
	if event.ID != 0 {
		eventTable.RawSetString("id", lua.LNumber(event.ID))
	}
	if event.CauseScript != "" {
		eventTable.RawSetString("caused_by", lua.LString(event.CauseScript))
	}
	if event.Manual {
		eventTable.RawSetString("manual", lua.LTrue)
	}

	// Event data - convert all values properly
	dataTable := L.NewTable()
	for k, v := range event.Data {
		dataTable.RawSetString(k, e.toLuaValue(L, v))
	}
	eventTable.RawSetString("data", dataTable)
	L.SetGlobal("event", eventTable)

	// State API
	stateTable := L.NewTable()
	L.SetField(stateTable, "get", L.NewFunction(e.stateGet))
	L.SetField(stateTable, "set", L.NewFunction(e.stateSet))
	L.SetField(stateTable, "delete", L.NewFunction(e.stateDelete))
	L.SetField(stateTable, "hysteresis", L.NewFunction(e.stateHysteresis))
	L.SetGlobal("state", stateTable)

	// Device API
	deviceTable := L.NewTable()
	L.SetField(deviceTable, "get", L.NewFunction(e.deviceGet))
	script := e.relScript(chain[len(chain)-1])
	L.SetField(deviceTable, "set", L.NewFunction(func(L *lua.LState) int {
		return e.deviceSet(L, event, script)
	}))
	L.SetField(deviceTable, "call", L.NewFunction(func(L *lua.LState) int {
		return e.deviceCall(L, chain)
	}))
	L.SetField(deviceTable, "manual", L.NewFunction(e.deviceManual))
	L.SetField(deviceTable, "release", L.NewFunction(e.deviceRelease))
	L.SetField(deviceTable, "history", L.NewFunction(e.deviceHistory))
	L.SetField(deviceTable, "stats", L.NewFunction(e.deviceStats))
	L.SetField(deviceTable, "trend", L.NewFunction(e.deviceTrend))
	L.SetField(deviceTable, "wait", L.NewFunction(e.deviceWait))
	L.SetGlobal("device", deviceTable)

	// Log functions
	logTable := L.NewTable()
	L.SetField(logTable, "info", L.NewFunction(e.logInfo))
	L.SetField(logTable, "warn", L.NewFunction(e.logWarn))
	L.SetField(logTable, "error", L.NewFunction(e.logError))
	L.SetGlobal("log", logTable)

	// Timer functions
	timerTable := L.NewTable()
	L.SetField(timerTable, "after", L.NewFunction(e.timerAfter))
	L.SetField(timerTable, "at", L.NewFunction(e.timerAt))
	L.SetField(timerTable, "every", L.NewFunction(e.timerEvery))
	L.SetField(timerTable, "cancel", L.NewFunction(e.timerCancel))
	L.SetField(timerTable, "list", L.NewFunction(e.timerList))
	L.SetField(timerTable, "schedule", L.NewFunction(e.timerSchedule))
	L.SetField(timerTable, "debounce", L.NewFunction(e.timerDebounce))
	L.SetField(timerTable, "throttle", L.NewFunction(e.timerThrottle))
	L.SetGlobal("timer", timerTable)

	e.registerHomeAPI(L, script)

	// Scene API
	sceneTable := L.NewTable()
	L.SetField(sceneTable, "apply", L.NewFunction(e.sceneApply))
	L.SetField(sceneTable, "list", L.NewFunction(e.sceneList))
	L.SetField(sceneTable, "capture", L.NewFunction(e.sceneCapture))
	L.SetGlobal("scene", sceneTable)

	// UDP send function
	udpTable := L.NewTable()
	L.SetField(udpTable, "send", L.NewFunction(e.udpSend))
	L.SetGlobal("udp", udpTable)
}

// parentContext returns the context bounding nested executions started from L.
func parentContext(L *lua.LState) context.Context {
	if ctx := L.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// registerDoSiblings registers the DoSiblings helper function
func (e *Executor) registerDoSiblings(L *lua.LState, currentScript string, event *types.Event, chain []string) {
	doSiblings := L.NewFunction(func(L *lua.LState) int {
		scriptDir := filepath.Dir(currentScript)

		entries, err := os.ReadDir(scriptDir)
		if err != nil {
			logger.Error("DoSiblings: failed to read directory %s: %v", scriptDir, err)
			L.Push(lua.LFalse)
			return 1
		}

		executed := 0
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".lua") {
				continue
			}

			siblingPath := filepath.Join(scriptDir, entry.Name())

			// Skip the current script and any script already running higher
			// in the chain: a sibling that also calls DoSiblings would
			// otherwise recurse forever.
			running := false
			for _, p := range chain {
				if p == siblingPath {
					running = true
					break
				}
			}
			if running {
				continue
			}

			logger.Debug("DoSiblings: executing %s", siblingPath)
			if err := e.execute(parentContext(L), chain, siblingPath, event); err != nil {
				logger.Error("DoSiblings: failed to execute %s: %v", siblingPath, err)
			} else {
				executed++
			}
		}

		logger.Debug("DoSiblings: executed %d sibling scripts", executed)
		L.Push(lua.LNumber(executed))
		return 1
	})

	L.SetGlobal("DoSiblings", doSiblings)
}

// State functions
func (e *Executor) stateGet(L *lua.LState) int {
	key := L.CheckString(1)
	value, err := e.storage.Get(key)
	if err != nil {
		L.Push(lua.LNil)
		return 1
	}
	L.Push(e.toLuaValue(L, value))
	return 1
}

func (e *Executor) stateSet(L *lua.LState) int {
	key := L.CheckString(1)
	value := e.fromLuaValue(L.Get(2))
	if err := e.storage.Set(key, value); err != nil {
		logger.Error("Failed to set state %s: %v", key, err)
	}
	return 0
}

func (e *Executor) stateDelete(L *lua.LState) int {
	key := L.CheckString(1)
	if err := e.storage.Delete(key); err != nil {
		logger.Error("Failed to delete state %s: %v", key, err)
	}
	return 0
}

// Device functions
func (e *Executor) deviceGet(L *lua.LState) int {
	id := L.CheckString(1)
	attrs, err := e.deviceManager.Get(id)
	if err != nil {
		logger.Error("Failed to get device %s: %v", id, err)
		L.Push(lua.LNil)
		return 1
	}

	table := L.NewTable()
	for k, v := range attrs {
		table.RawSetString(k, e.toLuaValue(L, v))
	}
	L.Push(table)
	return 1
}

func (e *Executor) deviceSet(L *lua.LState, event *types.Event, script string) int {
	id := L.CheckString(1)
	attrsTable := L.CheckTable(2)

	attrs := make(map[string]interface{})
	attrsTable.ForEach(func(key, value lua.LValue) {
		if keyStr, ok := key.(lua.LString); ok {
			attrs[string(keyStr)] = e.fromLuaValue(value)
		}
	})

	err := e.tracedSet(L, event, script, id, attrs, optForce(L, 3))
	if err != nil && !strings.Contains(err.Error(), "manual override") {
		logger.Error("Failed to set device %s: %v", id, err)
	}
	return pushResult(L, err)
}

// safeJoin joins elements under base and rejects results escaping base.
func safeJoin(base string, elems ...string) (string, bool) {
	joined := filepath.Join(append([]string{base}, elems...)...)
	rel, err := filepath.Rel(base, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return joined, true
}

func (e *Executor) deviceCall(L *lua.LState, chain []string) int {
	id := L.CheckString(1)
	action := L.CheckString(2)

	params := make(map[string]interface{})
	if L.GetTop() >= 3 {
		paramsTable := L.CheckTable(3)
		paramsTable.ForEach(func(key, value lua.LValue) {
			if keyStr, ok := key.(lua.LString); ok {
				params[string(keyStr)] = e.fromLuaValue(value)
			}
		})
	}

	if action == "" || strings.ContainsAny(action, `/\`) {
		logger.Error("Invalid action name: %q (device: %s)", action, id)
		L.Push(lua.LFalse)
		return 1
	}

	// Execute action script directly: config/events/device/{id}/actions/{action}.lua
	devicesBase := filepath.Join(e.configPath, "events", "device")
	scriptPath, ok := safeJoin(devicesBase, id, "actions", action+".lua")
	if !ok {
		logger.Error("Invalid device/action path (device: %s, action: %s)", id, action)
		L.Push(lua.LFalse)
		return 1
	}

	// Check if script exists
	if _, err := os.Stat(scriptPath); os.IsNotExist(err) {
		logger.Error("Action script not found: %s (device: %s, action: %s)", scriptPath, id, action)
		L.Push(lua.LFalse)
		return 1
	}

	// Create action event. It shares the caller's event ID so commands
	// sent by the action script are traced to the original event.
	event := &types.Event{
		Source:    "action",
		Type:      "call",
		Device:    id,
		Attribute: action,
		Data:      params,
		Timestamp: time.Now(),
	}
	if parent, ok := L.GetGlobal("event").(*lua.LTable); ok {
		if n, ok := parent.RawGetString("id").(lua.LNumber); ok {
			event.ID = uint64(n)
		}
	}

	// Execute action script in a new Lua state, bounded by the caller's deadline
	if err := e.execute(parentContext(L), chain, scriptPath, event); err != nil {
		logger.Error("Failed to execute action %s on %s: %v", action, id, err)
		L.Push(lua.LFalse)
		return 1
	}

	L.Push(lua.LTrue)
	return 1
}

// Log functions
func (e *Executor) logInfo(L *lua.LState) int {
	msg := L.CheckString(1)
	logger.Info("[LUA] %s", msg)
	return 0
}

func (e *Executor) logWarn(L *lua.LState) int {
	msg := L.CheckString(1)
	logger.Warn("[LUA] %s", msg)
	return 0
}

func (e *Executor) logError(L *lua.LState) int {
	msg := L.CheckString(1)
	logger.Error("[LUA] %s", msg)
	return 0
}

// UDP send function
// UdpSend(message, [host], [port])
// message — required: Lua string (can be text or binary, with \0 etc.)
// host    — optional, string, default "127.0.0.1"
// port    — optional, number, default 8125
// Returns: true/nil on success, false + error on failure
func (e *Executor) udpSend(L *lua.LState) int {
	// Check first argument — must be string (text or binary)
	if L.GetTop() < 1 {
		L.ArgError(1, "message expected")
		return 0
	}
	messageLua := L.CheckString(1) // Safe for binary strings!
	data := []byte(messageLua)     // Convert to []byte — works with any bytes including \0

	// Host (optional)
	host := "127.0.0.1"
	if L.GetTop() >= 2 {
		host = L.CheckString(2)
	}

	// Port (optional)
	port := 8125
	if L.GetTop() >= 3 {
		port = int(L.CheckNumber(3))
	}

	// Resolve address
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, fmt.Sprintf("%d", port)))
	if err != nil {
		L.Push(lua.LBool(false))
		L.Push(lua.LString("resolve error: " + err.Error()))
		return 2
	}

	// Send
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		L.Push(lua.LBool(false))
		L.Push(lua.LString("dial error: " + err.Error()))
		return 2
	}
	defer conn.Close()

	_, err = conn.Write(data)
	if err != nil {
		L.Push(lua.LBool(false))
		L.Push(lua.LString("write error: " + err.Error()))
		return 2
	}

	L.Push(lua.LBool(true))
	L.Push(lua.LNil)
	return 2
}

// Helper functions
func (e *Executor) toLuaValue(L *lua.LState, value interface{}) lua.LValue {
	if value == nil {
		return lua.LNil
	}

	switch v := value.(type) {
	case bool:
		return lua.LBool(v)
	case int:
		return lua.LNumber(v)
	case int8:
		return lua.LNumber(v)
	case int16:
		return lua.LNumber(v)
	case int32:
		return lua.LNumber(v)
	case int64:
		return lua.LNumber(v)
	case uint:
		return lua.LNumber(v)
	case uint8:
		return lua.LNumber(v)
	case uint16:
		return lua.LNumber(v)
	case uint32:
		return lua.LNumber(v)
	case uint64:
		return lua.LNumber(v)
	case float32:
		return lua.LNumber(v)
	case float64:
		return lua.LNumber(v)
	case string:
		return lua.LString(v)
	case []byte:
		// Convert binary data (like JPEG snapshots) to Lua string directly
		// In Lua, strings can hold binary data
		return lua.LString(string(v))
	case map[string]interface{}:
		table := L.NewTable()
		for k, val := range v {
			table.RawSetString(k, e.toLuaValue(L, val))
		}
		return table
	case []interface{}:
		table := L.NewTable()
		for i, val := range v {
			table.RawSetInt(i+1, e.toLuaValue(L, val))
		}
		return table
	default:
		// Fallback: try to convert to string
		return lua.LString(fmt.Sprintf("%v", v))
	}
}

func (e *Executor) fromLuaValue(value lua.LValue) interface{} {
	switch v := value.(type) {
	case *lua.LNilType:
		return nil
	case lua.LBool:
		return bool(v)
	case lua.LNumber:
		return float64(v)
	case lua.LString:
		return string(v)
	case *lua.LTable:
		// A table is an array only if its keys are exactly 1..n.
		n := v.Len()
		count := 0
		isArray := n > 0
		v.ForEach(func(key, _ lua.LValue) {
			count++
			num, ok := key.(lua.LNumber)
			if !ok || float64(num) != math.Trunc(float64(num)) || float64(num) < 1 || float64(num) > float64(n) {
				isArray = false
			}
		})
		if isArray && count == n {
			arr := make([]interface{}, n)
			for i := 1; i <= n; i++ {
				arr[i-1] = e.fromLuaValue(v.RawGetInt(i))
			}
			return arr
		}

		// Object: string keys as-is, other keys stringified
		obj := make(map[string]interface{})
		v.ForEach(func(key, val lua.LValue) {
			var k string
			switch kv := key.(type) {
			case lua.LString:
				k = string(kv)
			case lua.LNumber:
				k = strconv.FormatFloat(float64(kv), 'f', -1, 64)
			default:
				k = key.String()
			}
			obj[k] = e.fromLuaValue(val)
		})
		return obj
	default:
		return value.String()
	}
}

// Timer functions

type timerScheduler interface {
	AddTimerCallback(id string, triggerTime time.Time, callback *lua.LFunction, state *lua.LState)
}

type recurringTimerScheduler interface {
	AddRecurringTimerCallback(id string, interval time.Duration, callback *lua.LFunction, state *lua.LState)
}

// timerArgs parses ([id], callback) starting at argument 2.
func timerArgs(L *lua.LState) (string, *lua.LFunction) {
	if L.GetTop() >= 3 {
		return L.CheckString(2), L.CheckFunction(3)
	}
	return fmt.Sprintf("timer_%d", time.Now().UnixNano()), L.CheckFunction(2)
}

// secondsToDuration converts a (possibly fractional) number of seconds.
func secondsToDuration(seconds lua.LNumber) time.Duration {
	return time.Duration(float64(seconds) * float64(time.Second))
}

// timerAfter schedules a timer to run after specified duration
// Usage: timer.after(60, callback) or timer.after(60, "timer_id", callback)
func (e *Executor) timerAfter(L *lua.LState) int {
	sched, ok := e.scheduler.(timerScheduler)
	if !ok {
		logger.Warn("[LUA] Scheduler not available for timer.after")
		L.Push(lua.LNil)
		return 1
	}

	seconds := L.CheckNumber(1)
	timerID, callback := timerArgs(L)

	// Each pending timer holds a reference that keeps the state alive.
	if !e.AcquireStateReference(L) {
		logger.Error("[LUA] timer.after: Lua state not tracked")
		L.Push(lua.LNil)
		return 1
	}
	sched.AddTimerCallback(timerID, time.Now().Add(secondsToDuration(seconds)), callback, L)
	L.Push(lua.LString(timerID))
	return 1
}

// timerAt schedules a timer at specific time (HH:MM format)
// Usage: timer.at("17:30", callback) or timer.at("17:30", "timer_id", callback)
func (e *Executor) timerAt(L *lua.LState) int {
	sched, ok := e.scheduler.(timerScheduler)
	if !ok {
		logger.Warn("[LUA] Scheduler not available for timer.at")
		L.Push(lua.LNil)
		return 1
	}

	timeStr := L.CheckString(1)
	timerID, callback := timerArgs(L)

	// Parse HH:MM format
	var hour, minute int
	if _, err := fmt.Sscanf(timeStr, "%d:%d", &hour, &minute); err != nil ||
		hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		logger.Error("[LUA] Invalid time format: %s (expected HH:MM)", timeStr)
		L.Push(lua.LNil)
		return 1
	}

	now := time.Now()
	triggerTime := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())

	// If time has passed today, schedule for tomorrow (calendar day, DST-safe)
	if !triggerTime.After(now) {
		triggerTime = time.Date(now.Year(), now.Month(), now.Day()+1, hour, minute, 0, 0, now.Location())
	}

	if !e.AcquireStateReference(L) {
		logger.Error("[LUA] timer.at: Lua state not tracked")
		L.Push(lua.LNil)
		return 1
	}
	sched.AddTimerCallback(timerID, triggerTime, callback, L)
	L.Push(lua.LString(timerID))
	return 1
}

// timerEvery creates a recurring timer
// Usage: timer.every(300, callback) or timer.every(300, "timer_id", callback)
func (e *Executor) timerEvery(L *lua.LState) int {
	sched, ok := e.scheduler.(recurringTimerScheduler)
	if !ok {
		logger.Warn("[LUA] Scheduler not available for timer.every")
		L.Push(lua.LNil)
		return 1
	}

	seconds := L.CheckNumber(1)
	timerID, callback := timerArgs(L)

	interval := secondsToDuration(seconds)
	if interval < time.Second {
		logger.Error("[LUA] timer.every: interval must be at least 1 second, got %v", float64(seconds))
		L.Push(lua.LNil)
		return 1
	}

	if !e.AcquireStateReference(L) {
		logger.Error("[LUA] timer.every: Lua state not tracked")
		L.Push(lua.LNil)
		return 1
	}
	sched.AddRecurringTimerCallback(timerID, interval, callback, L)
	L.Push(lua.LString(timerID))
	return 1
}

// timerCancel cancels a timer
// Usage: timer.cancel("timer_id")
func (e *Executor) timerCancel(L *lua.LState) int {
	if e.scheduler == nil {
		logger.Warn("[LUA] Scheduler not available for timer.cancel")
		L.Push(lua.LFalse)
		return 1
	}

	timerID := L.CheckString(1)

	type schedulerInterface interface {
		RemoveTimer(id string) bool
	}

	if sched, ok := e.scheduler.(schedulerInterface); ok {
		result := sched.RemoveTimer(timerID)
		L.Push(lua.LBool(result))
	} else {
		logger.Error("[LUA] Scheduler type assertion failed")
		L.Push(lua.LFalse)
	}

	return 1
}

// timerList returns list of active timers
// Usage: local timers = timer.list()
func (e *Executor) timerList(L *lua.LState) int {
	if e.scheduler == nil {
		logger.Warn("[LUA] Scheduler not available for timer.list")
		L.Push(L.NewTable())
		return 1
	}

	type schedulerInterface interface {
		ListTimers() []string
	}

	if sched, ok := e.scheduler.(schedulerInterface); ok {
		timers := sched.ListTimers()
		sort.Strings(timers)
		table := L.NewTable()
		for i, id := range timers {
			table.RawSetInt(i+1, lua.LString(id))
		}
		L.Push(table)
	} else {
		logger.Error("[LUA] Scheduler type assertion failed")
		L.Push(L.NewTable())
	}

	return 1
}
