package scheduler

import (
	"errors"
	"fmt"
	"homescript-server/internal/events"
	executorpkg "homescript-server/internal/executor"
	"homescript-server/internal/logger"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nathan-osman/go-sunrise"
	lua "github.com/yuin/gopher-lua"
)

// Scheduler handles time-based events
type Scheduler struct {
	router      *events.Router
	executor    interface{} // Executor interface to avoid circular dependency
	stopChan    chan struct{}
	wg          sync.WaitGroup
	callbackWG  sync.WaitGroup // running timer callbacks
	location    *time.Location
	latitude    float64
	longitude   float64
	lastMinute  time.Time // start of the last minute whose events were processed
	lastDay     int
	sunriseTime time.Time
	sunsetTime  time.Time
	timers      map[string]*Timer
	timersMutex sync.RWMutex

	store     TimerStore                                            // persistent timers (optional)
	runScript func(script string, event *types.Event) error         // runs a persistent timer's script
	getState  func(deviceID string) (map[string]interface{}, error) // current device state for waiters
}

// TimerStore persists timers that must survive restarts.
type TimerStore interface {
	SaveTimer(rec storage.TimerRecord) error
	DeleteTimer(id string) error
	LoadTimers() ([]storage.TimerRecord, error)
}

// PersistentSpec describes a persistent timer (see types.TimerSpec).
type PersistentSpec = types.TimerSpec

// TimerInfo describes a timer for listing.
type TimerInfo struct {
	ID         string        `json:"id"`
	Kind       string        `json:"kind"` // once, every, daily, wait
	Next       time.Time     `json:"next"`
	Interval   time.Duration `json:"interval,omitempty"`
	Persistent bool          `json:"persistent"`
	Script     string        `json:"script,omitempty"`
	Device     string        `json:"device,omitempty"`
	Running    bool          `json:"running"`
}

// timerExecutor is the part of the executor the scheduler needs.
type timerExecutor interface {
	ExecuteCallback(callback *lua.LFunction, L *lua.LState, timerID string) error
	ReleaseStateReference(L *lua.LState)
}

// Timer represents a one-time or recurring scheduled event
type Timer struct {
	ID          string
	TriggerTime time.Time
	Callback    *lua.LFunction
	State       *lua.LState
	Recurring   bool
	Interval    time.Duration
	running     bool // recurring callback in progress (guarded by timersMutex)

	// Persistent timers run a script instead of a closure (State is nil).
	Persistent bool
	Script     string
	Data       map[string]interface{}
	Daily      string // HH:MM for daily persistent timers
	CatchUp    bool

	// Waiters (device.wait): OnMatch runs when the device state matches
	// conds; Callback (optional) runs on timeout.
	waitDevice string
	waitConds  []condition
	OnMatch    *lua.LFunction
}

// Config holds scheduler configuration
type Config struct {
	// Location for time calculations (optional, defaults to Local)
	Location *time.Location
	// Latitude for sunrise/sunset calculations (required for accurate times)
	Latitude float64
	// Longitude for sunrise/sunset calculations (required for accurate times)
	Longitude float64
}

// New creates a new scheduler
func New(router *events.Router, cfg Config) *Scheduler {
	location := cfg.Location
	if location == nil {
		location = time.Local
	}

	now := time.Now()

	s := &Scheduler{
		router:    router,
		stopChan:  make(chan struct{}),
		location:  location,
		latitude:  cfg.Latitude,
		longitude: cfg.Longitude,
		// Do not fire events for the minute already in progress at startup.
		lastMinute: minuteStart(now.In(location)),
		lastDay:    now.In(location).Day(),
		timers:     make(map[string]*Timer),
	}

	// Calculate sunrise/sunset for today
	s.updateSunTimes(now)

	return s
}

// SetPersistence enables persistent timers. runScript queues a script
// (path relative to the config directory). Must be called before Start.
func (s *Scheduler) SetPersistence(store TimerStore, runScript func(script string, event *types.Event) error) {
	s.store = store
	s.runScript = runScript
}

// SetStateGetter provides current device state for device.wait.
func (s *Scheduler) SetStateGetter(get func(deviceID string) (map[string]interface{}, error)) {
	s.getState = get
}

// SetExecutor sets the executor reference for callback execution.
// Must be called before Start.
func (s *Scheduler) SetExecutor(exec interface{}) {
	s.executor = exec
}

func minuteStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, t.Location())
}

// hasLuaScripts reports whether dir contains at least one .lua file
// (the router executes every .lua file in the directory).
func hasLuaScripts(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lua") {
			return true
		}
	}
	return false
}

// Start begins the scheduler
func (s *Scheduler) Start() {
	s.loadPersistent(time.Now())
	s.wg.Add(1)
	go s.run()
	logger.Info("Scheduler started")
}

// Stop gracefully stops the scheduler
func (s *Scheduler) Stop() {
	close(s.stopChan)
	s.wg.Wait()

	// Release all timer Lua states
	s.timersMutex.Lock()
	for _, timer := range s.timers {
		s.releaseTimerState(timer)
	}
	s.timers = make(map[string]*Timer)
	s.timersMutex.Unlock()

	// Wait for callbacks already running (each is bounded by the script timeout).
	s.callbackWG.Wait()

	logger.Info("Scheduler stopped")
}

func (s *Scheduler) run() {
	defer s.wg.Done()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	logger.Debug("Scheduler ticker started, checking events every second")

	for {
		select {
		case <-s.stopChan:
			logger.Debug("Scheduler received stop signal")
			return
		case now := <-ticker.C:
			// Check timers every second (they need 1-second precision)
			s.checkTimers(now)

			// Time events are deduplicated per minute, so checking on every
			// tick cannot double-fire and does not miss a minute when the
			// tick at second 0 is delayed or dropped.
			s.checkTimeEvents(now)
		}
	}
}

func (s *Scheduler) checkTimeEvents(now time.Time) {
	now = now.In(s.location)

	minute := now.Minute()
	hour := now.Hour()
	day := now.Day()
	weekday := int(now.Weekday())

	// Update sunrise/sunset times if day changed
	if day != s.lastDay {
		s.lastDay = day
		s.updateSunTimes(now)
	}

	if current := minuteStart(now); !current.Equal(s.lastMinute) {
		s.lastMinute = current

		logger.Debug("Minute changed: %02d:%02d, checking time events", hour, minute)

		// Check and trigger wildcard: *_* (every minute)
		s.checkAndTrigger("*_*", now, weekday)

		// Check and trigger wildcard: *_XX (every hour at specific minute)
		s.checkAndTrigger(fmt.Sprintf("*_%02d", minute), now, weekday)

		// Check and trigger wildcard: HH_* (every minute of specific hour)
		s.checkAndTrigger(fmt.Sprintf("%02d_*", hour), now, weekday)

		// Check and trigger custom time: HH_MM
		s.checkAndTrigger(fmt.Sprintf("%02d_%02d", hour, minute), now, weekday)

		// Check and trigger sunrise
		if !s.sunriseTime.IsZero() && hour == s.sunriseTime.Hour() && minute == s.sunriseTime.Minute() {
			if s.checkAndTrigger("sunrise", now, weekday) {
				logger.Info("Sunrise at %02d:%02d", hour, minute)
			}
		}

		// Check and trigger sunset
		if !s.sunsetTime.IsZero() && hour == s.sunsetTime.Hour() && minute == s.sunsetTime.Minute() {
			if s.checkAndTrigger("sunset", now, weekday) {
				logger.Info("Sunset at %02d:%02d", hour, minute)
			}
		}

		// Check sunrise/sunset offsets
		s.checkSunOffsetEvents(now, hour, minute, weekday)

		if minute == 0 {
			s.checkAndTrigger("every_hour", now, weekday)
		}
	}
}

// checkSunOffsetEvents checks for sunrise/sunset offset events
func (s *Scheduler) checkSunOffsetEvents(now time.Time, hour, minute, weekday int) {
	if s.sunriseTime.IsZero() || s.sunsetTime.IsZero() {
		return
	}

	sunrisePath := filepath.Join(s.router.GetBasePath(), "events", "time", "sunrise")
	s.checkOffsetDirectory(sunrisePath, s.sunriseTime, now, hour, minute, weekday)

	sunsetPath := filepath.Join(s.router.GetBasePath(), "events", "time", "sunset")
	s.checkOffsetDirectory(sunsetPath, s.sunsetTime, now, hour, minute, weekday)
}

// checkOffsetDirectory checks for offset time directories under sunrise/sunset
func (s *Scheduler) checkOffsetDirectory(basePath string, baseTime, now time.Time, currentHour, currentMinute, weekday int) {
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()

		// Parse offset format: -00_30 or +01_30
		if len(name) < 6 || (name[0] != '-' && name[0] != '+') {
			continue
		}

		sign := name[0]
		timeStr := name[1:]

		var offsetHour, offsetMinute int
		if _, err := fmt.Sscanf(timeStr, "%02d_%02d", &offsetHour, &offsetMinute); err != nil {
			continue
		}

		// Calculate offset in minutes
		offsetMinutes := offsetHour*60 + offsetMinute
		if sign == '-' {
			offsetMinutes = -offsetMinutes
		}

		// Calculate target time
		targetTime := baseTime.Add(time.Duration(offsetMinutes) * time.Minute)

		// Check if current time matches
		if targetTime.Hour() == currentHour && targetTime.Minute() == currentMinute {
			eventPath := fmt.Sprintf("sunrise/%s", name)
			if filepath.Base(basePath) == "sunset" {
				eventPath = fmt.Sprintf("sunset/%s", name)
			}

			// Check if handler scripts exist
			if hasLuaScripts(filepath.Join(basePath, name)) {
				s.triggerEvent(eventPath, now, weekday)
				logger.Info("Triggered offset event: %s at %02d:%02d", eventPath, currentHour, currentMinute)
			}
		}
	}
}

// checkTimers checks and triggers any due timers.
//
// Reference ownership: every timer in s.timers holds one reference on its
// Lua state. A fired one-time timer is removed from the map and its
// reference passes to the callback goroutine, which releases it when done.
// A recurring timer keeps its reference until it is cancelled or replaced.
func (s *Scheduler) checkTimers(now time.Time) {
	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()

	for id, timer := range s.timers {
		if now.Before(timer.TriggerTime) {
			continue
		}

		if timer.Persistent {
			s.firePersistent(timer, now)
			continue
		}

		if timer.Recurring {
			timer.TriggerTime = now.Add(timer.Interval)
			if timer.running {
				logger.Warn("Timer %s: previous callback still running, skipping this run", id)
				continue
			}
			timer.running = true
			logger.Debug("Timer %s rescheduled for %s", id, timer.TriggerTime.Format("15:04:05"))
		} else {
			delete(s.timers, id)
			logger.Debug("Timer %s removed (one-time)", id)
		}

		logger.Debug("Triggering timer: %s", id)
		s.callbackWG.Add(1)
		go s.executeTimerCallback(timer)
	}
}

// executeTimerCallback executes a timer callback in a goroutine
func (s *Scheduler) executeTimerCallback(timer *Timer) {
	defer s.callbackWG.Done()

	if timer.Callback == nil {
		// Waiter timeout without an on_timeout callback: nothing to run.
	} else if executor, ok := s.executor.(timerExecutor); ok {
		if err := executor.ExecuteCallback(timer.Callback, timer.State, timer.ID); err != nil {
			if errors.Is(err, executorpkg.ErrStateClosed) {
				logger.Debug("Timer %s skipped: %v", timer.ID, err)
			} else {
				logger.Error("Timer %s callback failed: %v", timer.ID, err)
			}
		}
	} else {
		logger.Error("Executor does not support ExecuteCallback")
	}

	if timer.Recurring {
		s.timersMutex.Lock()
		timer.running = false
		s.timersMutex.Unlock()
		return
	}

	// One-time timer: this goroutine owns its state reference.
	s.releaseTimerState(timer)
}

// releaseTimerState releases the Lua state reference held by a timer
func (s *Scheduler) releaseTimerState(timer *Timer) {
	if timer.State == nil || s.executor == nil {
		return
	}
	if executor, ok := s.executor.(timerExecutor); ok {
		executor.ReleaseStateReference(timer.State)
	} else {
		logger.Warn("Executor does not support ReleaseStateReference")
	}
}

// addTimer stores a timer, releasing the reference of a timer it replaces.
// Caller must hold timersMutex.
func (s *Scheduler) addTimer(timer *Timer) {
	if old, exists := s.timers[timer.ID]; exists {
		logger.Debug("Timer %s replaced", timer.ID)
		s.releaseTimerState(old)
		if old.Persistent && !timer.Persistent && s.store != nil {
			if err := s.store.DeleteTimer(old.ID); err != nil {
				logger.Error("Failed to delete persistent timer %s: %v", old.ID, err)
			}
		}
	}
	s.timers[timer.ID] = timer
}

// AddTimerCallback adds a one-time timer. The caller must have acquired a
// state reference for it; the scheduler releases it when the timer is done.
func (s *Scheduler) AddTimerCallback(id string, triggerTime time.Time, callback *lua.LFunction, state *lua.LState) {
	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()

	s.addTimer(&Timer{
		ID:          id,
		TriggerTime: triggerTime,
		Callback:    callback,
		State:       state,
		Recurring:   false,
	})

	logger.Info("Timer added: %s at %s", id, triggerTime.Format("2006-01-02 15:04:05"))
}

// AddRecurringTimerCallback adds a recurring timer. The caller must have
// acquired a state reference for it.
func (s *Scheduler) AddRecurringTimerCallback(id string, interval time.Duration, callback *lua.LFunction, state *lua.LState) {
	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()

	s.addTimer(&Timer{
		ID:          id,
		TriggerTime: time.Now().Add(interval),
		Callback:    callback,
		State:       state,
		Recurring:   true,
		Interval:    interval,
	})

	logger.Info("Recurring timer added: %s every %s", id, interval.String())
}

// RemoveTimer removes a timer by ID
func (s *Scheduler) RemoveTimer(id string) bool {
	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()

	timer, exists := s.timers[id]
	if !exists {
		return false
	}
	delete(s.timers, id)
	if timer.Persistent && s.store != nil {
		if err := s.store.DeleteTimer(id); err != nil {
			logger.Error("Failed to delete persistent timer %s: %v", id, err)
		}
	}
	// Safe even when called from this timer's own callback: the executor
	// closes the state only after the callback has finished.
	s.releaseTimerState(timer)

	logger.Info("Timer removed: %s", id)
	return true
}

// ListTimers returns all active timer IDs
func (s *Scheduler) ListTimers() []string {
	s.timersMutex.RLock()
	defer s.timersMutex.RUnlock()

	ids := make([]string, 0, len(s.timers))
	for id := range s.timers {
		ids = append(ids, id)
	}
	return ids
}

// updateSunTimes calculates sunrise and sunset times for the given day
func (s *Scheduler) updateSunTimes(now time.Time) {
	if s.latitude == 0 && s.longitude == 0 {
		logger.Error("Cannot calculate sunrise/sunset: no coordinates available")
		s.sunriseTime = time.Time{}
		s.sunsetTime = time.Time{}
		return
	}

	// SunriseSunset returns UTC time, convert to configured scheduler location.
	sunrise, sunset := sunrise.SunriseSunset(
		s.latitude, s.longitude,
		now.Year(), now.Month(), now.Day(),
	)

	s.sunriseTime = sunrise.In(s.location)
	s.sunsetTime = sunset.In(s.location)

	logger.Info("Calculated sun times for %s: sunrise %02d:%02d, sunset %02d:%02d",
		now.Format("2006-01-02"),
		s.sunriseTime.Hour(), s.sunriseTime.Minute(),
		s.sunsetTime.Hour(), s.sunsetTime.Minute())
}

func (s *Scheduler) triggerEvent(eventType string, now time.Time, weekday int) {
	if s.router == nil {
		logger.Error("Scheduler router is nil, cannot trigger event: %s", eventType)
		return
	}

	event := &types.Event{
		Source: "time",
		Type:   eventType,
		Data: map[string]interface{}{
			"time":    now.Unix(),
			"hour":    now.Hour(),
			"minute":  now.Minute(),
			"second":  now.Second(),
			"weekday": weekday,
		},
		Timestamp: now,
	}

	logger.Debug("Triggering time event: %s at %02d:%02d:%02d", eventType, now.Hour(), now.Minute(), now.Second())
	s.router.RouteEvent(event)
}

// checkAndTrigger checks if script exists and triggers event if it does
func (s *Scheduler) checkAndTrigger(eventType string, now time.Time, weekday int) bool {
	timeBasePath := filepath.Join(s.router.GetBasePath(), "events", "time")

	if hasLuaScripts(filepath.Join(timeBasePath, eventType)) {
		logger.Debug("Time event triggered: %s", eventType)
		s.triggerEvent(eventType, now, weekday)
		return true
	}
	return false
}
