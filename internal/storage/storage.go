package storage

import (
	"encoding/json"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
)

var stateBucket = []byte("state")

// Storage manages persistent state using bbolt
type Storage struct {
	db *bbolt.DB
}

// New creates a new Storage instance
func New(path string) (*Storage, error) {
	db, err := bbolt.Open(path, 0600, &bbolt.Options{
		Timeout: 1 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Create buckets
	err = db.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(stateBucket)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to create buckets: %w", err)
	}

	return &Storage{db: db}, nil
}

// Get retrieves a value from storage
func (s *Storage) Get(key string) (interface{}, error) {
	var value interface{}
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(stateBucket)
		data := b.Get([]byte(key))
		if data == nil {
			return fmt.Errorf("key not found: %s", key)
		}
		return json.Unmarshal(data, &value)
	})
	return value, err
}

// Set stores a value in storage
func (s *Storage) Set(key string, value interface{}) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(stateBucket)
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return b.Put([]byte(key), data)
	})
}

// Delete removes a value from storage
func (s *Storage) Delete(key string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(stateBucket)
		return b.Delete([]byte(key))
	})
}

// List returns all keys with a given prefix
func (s *Storage) List(prefix string) ([]string, error) {
	var keys []string
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(stateBucket)
		c := b.Cursor()

		prefixBytes := []byte(prefix)
		for k, _ := c.Seek(prefixBytes); k != nil && len(k) >= len(prefixBytes); k, _ = c.Next() {
			// Check if key starts with prefix
			match := true
			for i := 0; i < len(prefixBytes); i++ {
				if k[i] != prefixBytes[i] {
					match = false
					break
				}
			}
			if match {
				keys = append(keys, string(k))
			} else {
				break
			}
		}
		return nil
	})
	return keys, err
}

// Close closes the database
func (s *Storage) Close() error {
	return s.db.Close()
}

var timersBucket = []byte("timers")

// TimerRecord is a persisted timer. Persistent timers run a script file
// (relative to the config directory) instead of a Lua closure, so they can
// survive restarts.
type TimerRecord struct {
	ID       string                 `json:"id"`
	Script   string                 `json:"script"`
	Data     map[string]interface{} `json:"data,omitempty"`
	Next     time.Time              `json:"next"`
	Interval time.Duration          `json:"interval,omitempty"` // > 0 for recurring timers
	At       string                 `json:"at,omitempty"`       // "HH:MM" for daily timers
	CatchUp  bool                   `json:"catch_up"`           // fire once on start if missed
}

// SaveTimer stores or replaces a persistent timer.
func (s *Storage) SaveTimer(rec TimerRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(timersBucket)
		if err != nil {
			return err
		}
		return b.Put([]byte(rec.ID), data)
	})
}

// DeleteTimer removes a persistent timer (no error if absent).
func (s *Storage) DeleteTimer(id string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(timersBucket)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}

// LoadTimers returns all persistent timers.
func (s *Storage) LoadTimers() ([]TimerRecord, error) {
	var out []TimerRecord
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(timersBucket)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec TimerRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return fmt.Errorf("timer %s: %w", k, err)
			}
			out = append(out, rec)
			return nil
		})
	})
	return out, err
}
