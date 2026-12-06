package events

import (
	"sort"
	"strings"
	"sync"
	"time"

	"homescript-server/internal/history"
	"homescript-server/internal/types"
)

// JournalEntry is a summary of a routed event.
type JournalEntry struct {
	Seq          uint64      `json:"seq"`
	Time         time.Time   `json:"time"`
	Source       string      `json:"source"`
	Type         string      `json:"type"`
	Device       string      `json:"device,omitempty"`
	Attribute    string      `json:"attribute,omitempty"`
	Topic        string      `json:"topic,omitempty"`
	Value        interface{} `json:"value,omitempty"`
	Previous     interface{} `json:"previous,omitempty"`
	Changed      bool        `json:"changed"`
	Scripts      int         `json:"scripts"`
	ScriptNames  []string    `json:"script_names,omitempty"`
	CauseID      uint64      `json:"cause_id,omitempty"`
	CauseCommand uint64      `json:"cause_command,omitempty"`
	CauseScript  string      `json:"cause_script,omitempty"`
	Manual       bool        `json:"manual,omitempty"`
}

// Command is a device command sent by a script, a scene or the console.
type Command struct {
	Seq     uint64                 `json:"seq"`
	Time    time.Time              `json:"time"`
	EventID uint64                 `json:"event_id,omitempty"` // event being handled when it was sent (0: console)
	Script  string                 `json:"script"`
	Timer   string                 `json:"timer,omitempty"` // timer/waiter callback that sent it
	Device  string                 `json:"device"`
	Attrs   map[string]interface{} `json:"attrs"`
	Human   bool                   `json:"human,omitempty"`   // sent on behalf of a person (console, button link)
	Skipped string                 `json:"skipped,omitempty"` // not sent: reason (e.g. manual override)
}

// TraceStep is one link of a causal chain: an event and the command that
// caused it (nil for the root).
type TraceStep struct {
	Event   JournalEntry `json:"event"`
	Command *Command     `json:"command,omitempty"`
}

// Trace explains an event: why it happened and what it caused.
type Trace struct {
	Chain    []TraceStep    `json:"chain"`    // Chain[0] is the event itself, then its causes
	Commands []Command      `json:"commands"` // commands sent while handling the event
	Effects  []JournalEntry `json:"effects"`  // events those commands caused
}

// AttributionWindow is how long after a command a matching state change is
// attributed to it.
const AttributionWindow = 30 * time.Second

// Journal keeps recent events and commands in fixed-size rings.
type Journal struct {
	mu       sync.Mutex
	entries  []JournalEntry
	commands []Command
	next     uint64
	nextCmd  uint64
	size     int
	cmdSize  int
}

// NewJournal creates a journal keeping size events (and size/2 commands).
func NewJournal(size int) *Journal {
	return &Journal{size: size, cmdSize: max(size/2, 10)}
}

// Add records an event, assigns its ID and returns it.
func (j *Journal) Add(e *types.Event, scripts []string) uint64 {
	entry := JournalEntry{
		Time:         e.Timestamp,
		Source:       e.Source,
		Type:         e.Type,
		Device:       e.Device,
		Attribute:    e.Attribute,
		Topic:        e.Topic,
		Previous:     e.Previous,
		Changed:      e.Changed,
		Scripts:      len(scripts),
		ScriptNames:  scripts,
		CauseID:      e.CauseID,
		CauseCommand: e.CauseCommand,
		CauseScript:  e.CauseScript,
		Manual:       e.Manual,
	}
	if e.Attribute != "" {
		if v, ok := e.Data[e.Attribute]; ok {
			if _, isBytes := v.([]byte); !isBytes {
				entry.Value = v
			}
		}
	}
	if entry.Time.IsZero() {
		entry.Time = time.Now()
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	j.next++
	entry.Seq = j.next
	e.ID = entry.Seq
	j.entries = append(j.entries, entry)
	if len(j.entries) > j.size {
		j.entries = append([]JournalEntry(nil), j.entries[len(j.entries)-j.size:]...)
	}
	return entry.Seq
}

// AddCommand records a device command.
func (j *Journal) AddCommand(c Command) {
	if c.Time.IsZero() {
		c.Time = time.Now()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.nextCmd++
	c.Seq = j.nextCmd
	j.commands = append(j.commands, c)
	if len(j.commands) > j.cmdSize {
		j.commands = append([]Command(nil), j.commands[len(j.commands)-j.cmdSize:]...)
	}
}

// RecordCommand implements the executor's command recorder.
func (j *Journal) RecordCommand(eventID uint64, script, timer, device string, attrs map[string]interface{}) {
	j.AddCommand(Command{EventID: eventID, Script: script, Timer: timer, Device: device, Attrs: attrs})
}

// Attribute finds the newest command, sent within AttributionWindow before
// now, that set attr of device to value (TOGGLE matches any state).
func (j *Journal) Attribute(device, attr string, value interface{}, now time.Time) *Command {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.commands) - 1; i >= 0; i-- {
		c := j.commands[i]
		if now.Sub(c.Time) > AttributionWindow {
			break
		}
		if c.Device != device || c.Skipped != "" {
			continue
		}
		want, ok := c.Attrs[attr]
		if !ok {
			continue
		}
		if s, isStr := want.(string); (isStr && attr == "state" && strings.EqualFold(s, "TOGGLE")) || history.LooseEqual(value, want) {
			cmd := c
			return &cmd
		}
	}
	return nil
}

// Since returns up to max entries with Seq > since (oldest first).
func (j *Journal) Since(since uint64, max int) []JournalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	i := sort.Search(len(j.entries), func(i int) bool { return j.entries[i].Seq > since })
	out := append([]JournalEntry(nil), j.entries[i:]...)
	if max > 0 && len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

func (j *Journal) entry(seq uint64) (JournalEntry, bool) {
	i := sort.Search(len(j.entries), func(i int) bool { return j.entries[i].Seq >= seq })
	if i < len(j.entries) && j.entries[i].Seq == seq {
		return j.entries[i], true
	}
	return JournalEntry{}, false
}

func (j *Journal) command(seq uint64) (Command, bool) {
	i := sort.Search(len(j.commands), func(i int) bool { return j.commands[i].Seq >= seq })
	if i < len(j.commands) && j.commands[i].Seq == seq {
		return j.commands[i], true
	}
	return Command{}, false
}

// Get returns a journaled event.
func (j *Journal) Get(seq uint64) (JournalEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.entry(seq)
}

// LastChange returns the newest event that changed an attribute of device
// (attr may be empty for any attribute).
func (j *Journal) LastChange(device, attr string) (JournalEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.entries) - 1; i >= 0; i-- {
		e := j.entries[i]
		if e.Device == device && e.Changed && e.Source == "device" && (attr == "" || e.Attribute == attr) {
			return e, true
		}
	}
	return JournalEntry{}, false
}

// Trace explains event seq. ok is false if it is no longer in the journal.
func (j *Journal) Trace(seq uint64) (Trace, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()

	e, ok := j.entry(seq)
	if !ok {
		return Trace{}, false
	}
	tr := Trace{Commands: []Command{}, Effects: []JournalEntry{}}

	seen := map[uint64]bool{}
	for depth := 0; depth < 16 && !seen[e.Seq]; depth++ {
		seen[e.Seq] = true
		step := TraceStep{Event: e}
		if e.CauseCommand != 0 {
			if c, ok := j.command(e.CauseCommand); ok {
				step.Command = &c
			}
		}
		tr.Chain = append(tr.Chain, step)
		if e.CauseID == 0 {
			break
		}
		parent, ok := j.entry(e.CauseID)
		if !ok {
			break
		}
		e = parent
	}

	for _, c := range j.commands {
		if c.EventID == seq {
			tr.Commands = append(tr.Commands, c)
		}
	}
	for _, x := range j.entries {
		if x.CauseID == seq {
			tr.Effects = append(tr.Effects, x)
		}
	}
	return tr, true
}
