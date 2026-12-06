// Package history keeps a short in-memory history of numeric device
// attributes and computes their dynamics (min/max/avg/delta/rate).
package history

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Point is one sample.
type Point struct {
	T time.Time `json:"t"`
	V float64   `json:"v"`
}

// Stats summarizes a window of samples.
type Stats struct {
	Count      int       `json:"count"`
	First      float64   `json:"first"`
	Last       float64   `json:"last"`
	Min        float64   `json:"min"`
	Max        float64   `json:"max"`
	Avg        float64   `json:"avg"`
	Delta      float64   `json:"delta"`        // last - first
	RatePerMin float64   `json:"rate_per_min"` // linear-regression slope, units per minute
	Trend      string    `json:"trend"`        // "rising", "falling" or "stable"
	Since      time.Time `json:"since"`        // time of first sample in window
	Until      time.Time `json:"until"`        // time of last sample
}

// Store holds samples per (device, attribute).
type Store struct {
	mu        sync.RWMutex
	series    map[string][]Point
	retention time.Duration
	maxPoints int
}

// New creates a store keeping samples for retention, at most maxPoints per series.
func New(retention time.Duration, maxPoints int) *Store {
	return &Store{
		series:    make(map[string][]Point),
		retention: retention,
		maxPoints: maxPoints,
	}
}

func key(device, attr string) string { return device + "\x00" + attr }

// Numeric converts a state value to float64 if it is numeric.
func Numeric(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

// Record adds a sample if v is numeric.
func (s *Store) Record(device, attr string, v interface{}, t time.Time) {
	f, ok := Numeric(v)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	k := key(device, attr)
	pts := append(s.series[k], Point{T: t, V: f})

	// Drop samples older than retention and enforce the cap.
	cut := 0
	limit := t.Add(-s.retention)
	for cut < len(pts) && pts[cut].T.Before(limit) {
		cut++
	}
	if over := len(pts) - cut - s.maxPoints; over > 0 {
		cut += over
	}
	if cut > 0 {
		pts = append([]Point(nil), pts[cut:]...)
	}
	s.series[k] = pts
}

// Forget drops all series of a device.
func (s *Store) Forget(device string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := device + "\x00"
	for k := range s.series {
		if strings.HasPrefix(k, prefix) {
			delete(s.series, k)
		}
	}
}

// Query returns samples newer than now-window (window <= 0 means all).
func (s *Store) Query(device, attr string, window time.Duration, now time.Time) []Point {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pts := s.series[key(device, attr)]
	if window > 0 {
		limit := now.Add(-window)
		i := sort.Search(len(pts), func(i int) bool { return !pts[i].T.Before(limit) })
		pts = pts[i:]
	}
	return append([]Point(nil), pts...)
}

// Attributes returns attribute names with history for a device.
func (s *Store) Attributes(device string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	prefix := device + "\x00"
	var out []string
	for k := range s.series {
		if strings.HasPrefix(k, prefix) {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
	}
	sort.Strings(out)
	return out
}

// Compute returns statistics for samples; ok is false when there are none.
func Compute(pts []Point) (Stats, bool) {
	if len(pts) == 0 {
		return Stats{}, false
	}
	st := Stats{
		Count: len(pts),
		First: pts[0].V,
		Last:  pts[len(pts)-1].V,
		Min:   pts[0].V,
		Max:   pts[0].V,
		Since: pts[0].T,
		Until: pts[len(pts)-1].T,
	}
	sum := 0.0
	for _, p := range pts {
		sum += p.V
		st.Min = math.Min(st.Min, p.V)
		st.Max = math.Max(st.Max, p.V)
	}
	st.Avg = sum / float64(len(pts))
	st.Delta = st.Last - st.First

	if len(pts) >= 2 {
		// Least-squares slope with x in minutes since the first sample.
		var sx, sy, sxx, sxy float64
		n := float64(len(pts))
		for _, p := range pts {
			x := p.T.Sub(pts[0].T).Minutes()
			sx += x
			sy += p.V
			sxx += x * x
			sxy += x * p.V
		}
		if den := n*sxx - sx*sx; den != 0 {
			st.RatePerMin = (n*sxy - sx*sy) / den
		}
	}
	st.Trend = Trend(st, DefaultMinChange(st))
	return st, true
}

// Trend values.
const (
	Rising  = "rising"
	Falling = "falling"
	Stable  = "stable"
)

// DefaultMinChange is the default threshold for Trend: 0.5% of the mean
// magnitude (at least 0.01), so sensor noise is not reported as a trend.
func DefaultMinChange(st Stats) float64 {
	return math.Max(math.Abs(st.Avg)*0.005, 0.01)
}

// Trend classifies a window: the regression-predicted change over the
// window must exceed minChange to count as rising or falling.
func Trend(st Stats, minChange float64) string {
	if st.Count < 2 {
		return Stable
	}
	change := st.RatePerMin * st.Until.Sub(st.Since).Minutes()
	switch {
	case change > minChange:
		return Rising
	case change < -minChange:
		return Falling
	default:
		return Stable
	}
}

// Hysteresis switches on when v >= high and off when v <= low; between the
// thresholds it keeps the previous state (off if there is none). This stops
// a value hovering around one threshold from flapping.
func Hysteresis(prev, havePrev bool, v, low, high float64) bool {
	switch {
	case v >= high:
		return true
	case v <= low:
		return false
	case havePrev:
		return prev
	default:
		return false
	}
}

// LooseEqual compares numbers numerically and everything else as
// case-insensitive text ("ON" == "on", true == "true", 1 == "1").
func LooseEqual(a, b interface{}) bool {
	if _, isStr := a.(string); !isStr {
		if x, ok := Numeric(a); ok {
			if y, ok := Numeric(b); ok {
				return x == y
			}
		}
	}
	return strings.EqualFold(fmt.Sprint(a), fmt.Sprint(b))
}
