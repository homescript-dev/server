package history

import (
	"math"
	"testing"
	"time"
)

func TestRecordQueryStats(t *testing.T) {
	s := New(time.Hour, 100)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 11; i++ {
		// +0.5 per minute
		s.Record("sensor", "temperature", 20+0.5*float64(i), t0.Add(time.Duration(i)*time.Minute))
	}
	s.Record("sensor", "state", "ON", t0) // non-numeric ignored
	s.Record("sensor", "humidity", "41.5", t0)

	now := t0.Add(10 * time.Minute)
	st, ok := Compute(s.Query("sensor", "temperature", 0, now))
	if !ok || st.Count != 11 || st.First != 20 || st.Last != 25 || st.Delta != 5 {
		t.Fatalf("unexpected stats %+v", st)
	}
	if math.Abs(st.RatePerMin-0.5) > 1e-9 {
		t.Errorf("rate = %v, want 0.5", st.RatePerMin)
	}
	if st.Trend != Rising {
		t.Errorf("trend = %s, want rising", st.Trend)
	}
	if st.Min != 20 || st.Max != 25 || st.Avg != 22.5 {
		t.Errorf("min/max/avg = %v/%v/%v", st.Min, st.Max, st.Avg)
	}

	if got := len(s.Query("sensor", "temperature", 5*time.Minute, now)); got != 6 {
		t.Errorf("window query returned %d points, want 6", got)
	}
	if attrs := s.Attributes("sensor"); len(attrs) != 2 {
		t.Errorf("attributes = %v", attrs)
	}
}

func TestRetentionAndCap(t *testing.T) {
	s := New(10*time.Minute, 5)
	t0 := time.Now()
	for i := 0; i < 20; i++ {
		s.Record("d", "v", float64(i), t0.Add(time.Duration(i)*time.Minute))
	}
	pts := s.Query("d", "v", 0, t0.Add(20*time.Minute))
	if len(pts) != 5 || pts[len(pts)-1].V != 19 {
		t.Fatalf("got %d points, last %v", len(pts), pts[len(pts)-1].V)
	}
}

func TestTrendStableAndFalling(t *testing.T) {
	t0 := time.Now()
	noisy := []Point{{t0, 22.0}, {t0.Add(time.Minute), 22.05}, {t0.Add(2 * time.Minute), 21.98}, {t0.Add(3 * time.Minute), 22.02}}
	if st, _ := Compute(noisy); st.Trend != Stable {
		t.Errorf("noise trend = %s, want stable", st.Trend)
	}
	falling := []Point{{t0, 30}, {t0.Add(time.Minute), 29}, {t0.Add(2 * time.Minute), 28}}
	if st, _ := Compute(falling); st.Trend != Falling || st.RatePerMin != -1 {
		t.Errorf("falling = %+v", st)
	}
}

func TestHysteresis(t *testing.T) {
	on, have := false, false
	steps := []struct {
		v    float64
		want bool
	}{
		{21, false}, // in band, no previous state
		{22.5, true},
		{21.9, true}, // stays on inside the band
		{20.1, true},
		{20, false},
		{21.5, false}, // stays off inside the band
		{22, true},
	}
	for i, s := range steps {
		on, have = Hysteresis(on, have, s.v, 20, 22), true
		if on != s.want {
			t.Fatalf("step %d (v=%v): got %v, want %v", i, s.v, on, s.want)
		}
	}
}
