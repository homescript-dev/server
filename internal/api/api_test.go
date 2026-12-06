package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"homescript-server/internal/devices"
	"homescript-server/internal/events"
	"homescript-server/internal/scenes"
	"homescript-server/internal/scheduler"
	"homescript-server/internal/types"
)

func newTestServer(t *testing.T, token string) (*httptest.Server, *devices.Manager) {
	t.Helper()
	dm := devices.New(nil, []*types.Device{{ID: "sensor", Type: "numeric"}})
	sm := scenes.New(t.TempDir())
	reloads := 0
	s := New(Deps{
		Version:   "test",
		Started:   time.Now(),
		Devices:   dm,
		Scheduler: scheduler.New(events.New(t.TempDir(), nil), scheduler.Config{}),
		Scenes:    sm,
		Journal:   events.NewJournal(10),
		Reload:    func() error { reloads++; return nil },
		RunScript: func(string, *types.Event) error { return nil },
	}, token)
	ts := httptest.NewServer(s.srv.Handler)
	t.Cleanup(ts.Close)
	return ts, dm
}

func TestAPIRequiresToken(t *testing.T) {
	ts, _ := newTestServer(t, "secret")
	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without token = %d", resp.StatusCode)
	}

	if _, err := NewClient(strings.TrimPrefix(ts.URL, "http://"), "wrong").Status(); err == nil {
		t.Fatal("wrong token accepted")
	}
	st, err := NewClient(ts.URL, "secret").Status()
	if err != nil || st.Version != "test" || st.Devices != 1 {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

func TestAPIDeviceDetailHasTrend(t *testing.T) {
	ts, dm := newTestServer(t, "")
	c := NewClient(ts.URL, "")
	dm.UpdateState("sensor", map[string]interface{}{"temperature": 20.0})
	time.Sleep(10 * time.Millisecond)
	dm.UpdateState("sensor", map[string]interface{}{"temperature": 25.0})

	d, err := c.Device("sensor")
	if err != nil {
		t.Fatal(err)
	}
	if d.State["temperature"] != 25.0 || d.Stats["temperature"].Trend != "rising" {
		t.Fatalf("detail = %+v", d)
	}
	if _, err := c.Device("nope"); err == nil {
		t.Fatal("unknown device accepted")
	}
	if err := c.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := c.CancelTimer("none"); err == nil {
		t.Fatal("cancel of unknown timer succeeded")
	}
}
