package scheduler

import (
	"fmt"
	"sort"
	"time"

	"homescript-server/internal/logger"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"

	lua "github.com/yuin/gopher-lua"
)

// parseHHMM parses "HH:MM".
func parseHHMM(s string) (int, int, error) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("invalid time %q (expected HH:MM)", s)
	}
	return h, m, nil
}

// nextAt returns the next occurrence of HH:MM strictly after now.
func nextAt(hhmm string, now time.Time) (time.Time, error) {
	h, m, err := parseHHMM(hhmm)
	if err != nil {
		return time.Time{}, err
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if !t.After(now) {
		t = time.Date(now.Year(), now.Month(), now.Day()+1, h, m, 0, 0, now.Location())
	}
	return t, nil
}

// nextPersistentRun computes the run after now for a recurring timer.
func nextPersistentRun(t *Timer, now time.Time) time.Time {
	if t.Daily != "" {
		next, err := nextAt(t.Daily, now)
		if err == nil {
			return next
		}
	}
	return now.Add(t.Interval)
}

func (t *Timer) record() storage.TimerRecord {
	rec := storage.TimerRecord{
		ID:      t.ID,
		Script:  t.Script,
		Data:    t.Data,
		Next:    t.TriggerTime,
		At:      t.Daily,
		CatchUp: t.CatchUp,
	}
	if t.Recurring && t.Daily == "" {
		rec.Interval = t.Interval
	}
	return rec
}

// SchedulePersistent adds (or replaces) a persistent timer and saves it.
func (s *Scheduler) SchedulePersistent(spec PersistentSpec) error {
	if s.store == nil || s.runScript == nil {
		return fmt.Errorf("persistent timers are not enabled")
	}
	if spec.ID == "" || spec.Script == "" {
		return fmt.Errorf("persistent timer needs id and script")
	}

	now := time.Now()
	t := &Timer{
		ID:         spec.ID,
		Persistent: true,
		Script:     spec.Script,
		Data:       spec.Data,
		CatchUp:    spec.CatchUp,
	}

	set := 0
	if spec.After > 0 {
		set++
		t.TriggerTime = now.Add(spec.After)
	}
	if spec.At != "" {
		set++
		next, err := nextAt(spec.At, now)
		if err != nil {
			return err
		}
		t.TriggerTime = next
	}
	if spec.Daily != "" {
		set++
		next, err := nextAt(spec.Daily, now)
		if err != nil {
			return err
		}
		t.TriggerTime, t.Recurring, t.Daily = next, true, spec.Daily
	}
	if spec.Every > 0 {
		set++
		if spec.Every < time.Second {
			return fmt.Errorf("every must be at least 1 second")
		}
		t.TriggerTime, t.Recurring, t.Interval = now.Add(spec.Every), true, spec.Every
	}
	if set != 1 {
		return fmt.Errorf("exactly one of after, at, daily, every is required")
	}

	if err := s.store.SaveTimer(t.record()); err != nil {
		return fmt.Errorf("save timer: %w", err)
	}

	s.timersMutex.Lock()
	s.addTimer(t)
	s.timersMutex.Unlock()

	logger.Info("Persistent timer %s scheduled at %s (script %s)", t.ID, t.TriggerTime.Format("2006-01-02 15:04:05"), t.Script)
	return nil
}

// loadPersistent restores persistent timers from storage.
func (s *Scheduler) loadPersistent(now time.Time) {
	if s.store == nil {
		return
	}
	recs, err := s.store.LoadTimers()
	if err != nil {
		logger.Error("Failed to load persistent timers: %v", err)
		return
	}

	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()

	for _, rec := range recs {
		t := &Timer{
			ID:          rec.ID,
			TriggerTime: rec.Next,
			Persistent:  true,
			Script:      rec.Script,
			Data:        rec.Data,
			Daily:       rec.At,
			Interval:    rec.Interval,
			Recurring:   rec.At != "" || rec.Interval > 0,
			CatchUp:     rec.CatchUp,
		}

		if t.TriggerTime.Before(now) {
			switch {
			case t.CatchUp:
				// Missed while stopped: run once right away.
				logger.Info("Persistent timer %s missed at %s, running now", t.ID, t.TriggerTime.Format("2006-01-02 15:04"))
				t.TriggerTime = now
			case t.Recurring:
				t.TriggerTime = nextPersistentRun(t, now)
				if err := s.store.SaveTimer(t.record()); err != nil {
					logger.Error("Failed to save timer %s: %v", t.ID, err)
				}
			default:
				logger.Info("Persistent timer %s expired while stopped, dropping", t.ID)
				if err := s.store.DeleteTimer(t.ID); err != nil {
					logger.Error("Failed to delete timer %s: %v", t.ID, err)
				}
				continue
			}
		}
		s.timers[t.ID] = t
	}
	if len(recs) > 0 {
		logger.Info("Loaded %d persistent timer(s)", len(s.timers))
	}
}

// firePersistent runs a due persistent timer. Caller holds timersMutex.
func (s *Scheduler) firePersistent(t *Timer, now time.Time) {
	data := make(map[string]interface{}, len(t.Data)+1)
	for k, v := range t.Data {
		data[k] = v
	}
	data["timer_id"] = t.ID

	event := &types.Event{
		Source:    "timer",
		Type:      "fire",
		Attribute: t.ID,
		Data:      data,
		Timestamp: now,
	}
	if err := s.runScript(t.Script, event); err != nil {
		logger.Error("Persistent timer %s: %v", t.ID, err)
	}

	if t.Recurring {
		t.TriggerTime = nextPersistentRun(t, now)
		if err := s.store.SaveTimer(t.record()); err != nil {
			logger.Error("Failed to save timer %s: %v", t.ID, err)
		}
		return
	}
	delete(s.timers, t.ID)
	if err := s.store.DeleteTimer(t.ID); err != nil {
		logger.Error("Failed to delete timer %s: %v", t.ID, err)
	}
}

// AddWaiter registers a device.wait: onMatch runs (in state L) as soon as
// the device state satisfies cond; onTimeout (optional) runs after timeout.
// The caller must have acquired a state reference; on error it must release it.
func (s *Scheduler) AddWaiter(id, device string, cond map[string]interface{}, timeout time.Duration, onMatch, onTimeout *lua.LFunction, L *lua.LState) error {
	conds, err := parseConditions(cond)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}

	t := &Timer{
		ID:          id,
		TriggerTime: time.Now().Add(timeout),
		Callback:    onTimeout,
		State:       L,
		waitDevice:  device,
		waitConds:   conds,
		OnMatch:     onMatch,
	}

	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()
	s.addTimer(t)

	// Already satisfied?
	if s.getState != nil {
		if state, err := s.getState(device); err == nil && matchAll(conds, state) {
			s.fireWaiter(t)
			return nil
		}
	}
	logger.Debug("Waiter %s registered for %s (timeout %v)", id, device, timeout)
	return nil
}

// CheckWaiters is called on every device state update.
func (s *Scheduler) CheckWaiters(device string, state map[string]interface{}) {
	s.timersMutex.Lock()
	defer s.timersMutex.Unlock()
	for _, t := range s.timers {
		if t.waitDevice == device && t.OnMatch != nil && matchAll(t.waitConds, state) {
			s.fireWaiter(t)
		}
	}
}

// fireWaiter runs OnMatch instead of the timeout callback. Caller holds timersMutex.
func (s *Scheduler) fireWaiter(t *Timer) {
	delete(s.timers, t.ID)
	logger.Debug("Waiter %s matched", t.ID)
	matched := *t
	matched.Callback = t.OnMatch
	s.callbackWG.Add(1)
	go s.executeTimerCallback(&matched)
}

// Timers returns details of all timers sorted by next run.
func (s *Scheduler) Timers() []TimerInfo {
	s.timersMutex.RLock()
	defer s.timersMutex.RUnlock()

	out := make([]TimerInfo, 0, len(s.timers))
	for _, t := range s.timers {
		info := TimerInfo{
			ID:         t.ID,
			Kind:       "once",
			Next:       t.TriggerTime,
			Persistent: t.Persistent,
			Script:     t.Script,
			Device:     t.waitDevice,
			Running:    t.running,
		}
		switch {
		case t.waitDevice != "":
			info.Kind = "wait"
		case t.Daily != "":
			info.Kind = "daily"
		case t.Recurring:
			info.Kind = "every"
			info.Interval = t.Interval
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Next.Before(out[j].Next) })
	return out
}
