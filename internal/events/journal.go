package events

import (
	"sync"
	"time"

	"homescript-server/internal/types"
)

// JournalEntry is a summary of a routed event (for the console).
type JournalEntry struct {
	Seq       uint64      `json:"seq"`
	Time      time.Time   `json:"time"`
	Source    string      `json:"source"`
	Type      string      `json:"type"`
	Device    string      `json:"device,omitempty"`
	Attribute string      `json:"attribute,omitempty"`
	Topic     string      `json:"topic,omitempty"`
	Value     interface{} `json:"value,omitempty"`
	Previous  interface{} `json:"previous,omitempty"`
	Changed   bool        `json:"changed"`
	Scripts   int         `json:"scripts"`
}

// Journal is a fixed-size ring of recent events.
type Journal struct {
	mu      sync.Mutex
	entries []JournalEntry
	next    uint64
	size    int
}

// NewJournal creates a journal keeping size entries.
func NewJournal(size int) *Journal {
	return &Journal{size: size}
}

// Add records an event.
func (j *Journal) Add(e *types.Event, scripts int) {
	entry := JournalEntry{
		Time:      e.Timestamp,
		Source:    e.Source,
		Type:      e.Type,
		Device:    e.Device,
		Attribute: e.Attribute,
		Topic:     e.Topic,
		Previous:  e.Previous,
		Changed:   e.Changed,
		Scripts:   scripts,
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
	j.entries = append(j.entries, entry)
	if len(j.entries) > j.size {
		j.entries = append([]JournalEntry(nil), j.entries[len(j.entries)-j.size:]...)
	}
}

// Since returns up to max entries with Seq > since (oldest first).
func (j *Journal) Since(since uint64, max int) []JournalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]JournalEntry, 0)
	for _, e := range j.entries {
		if e.Seq > since {
			out = append(out, e)
		}
	}
	if max > 0 && len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}
