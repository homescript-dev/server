// Package api is the local control API used by the TUI console.
//
// It listens on localhost by default; set a token to require
// "Authorization: Bearer <token>".
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"time"

	"homescript-server/internal/ai"
	"homescript-server/internal/events"
	"homescript-server/internal/history"
	"homescript-server/internal/home"
	"homescript-server/internal/logger"
	"homescript-server/internal/modes"
	"homescript-server/internal/rooms"
	"homescript-server/internal/scenes"
	"homescript-server/internal/scheduler"
	"homescript-server/internal/types"
)

// Devices is the device manager surface used by the API.
type Devices interface {
	ListDevices() []*types.Device
	Get(id string) (map[string]interface{}, error)
	Set(id string, attrs map[string]interface{}) error
	History() *history.Store
}

// Deps are the server components exposed by the API.
type Deps struct {
	Version       string
	Started       time.Time
	MQTTConnected func() bool
	Devices       Devices
	Scheduler     *scheduler.Scheduler
	Scenes        *scenes.Manager
	Journal       *events.Journal
	Reload        func() error
	RunScript     func(script string, event *types.Event) error
	AI            *ai.Assistant // optional
	Home          *home.Home
	Rooms         *rooms.Rooms
	Modes         *modes.Manager
}

// Manual is implemented by devices.Manager.
type Manual interface {
	ManualUntil(id string) (time.Time, bool)
	ReleaseManual(id string)
}

// Status is the server summary.
type Status struct {
	Version       string    `json:"version"`
	Started       time.Time `json:"started"`
	Uptime        string    `json:"uptime"`
	MQTTConnected bool      `json:"mqtt_connected"`
	Devices       int       `json:"devices"`
	Timers        int       `json:"timers"`
	Scenes        int       `json:"scenes"`
	AI            string    `json:"ai,omitempty"` // provider:model, empty if disabled
	Mode          string    `json:"mode,omitempty"`
}

// Room is a device group.
type Room struct {
	Name    string   `json:"name"`
	Devices []string `json:"devices"`
}

// Modes lists modes.
type Modes struct {
	Current string   `json:"current"`
	Modes   []string `json:"modes"`
}

// Device is a device with its current state.
type Device struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Type        string                 `json:"type"`
	State       map[string]interface{} `json:"state"`
	ManualUntil *time.Time             `json:"manual_until,omitempty"`
}

// DeviceDetail adds dynamics of numeric attributes.
type DeviceDetail struct {
	Device
	Stats map[string]history.Stats `json:"stats"` // per numeric attribute, last hour
}

// Server serves the control API.
type Server struct {
	deps  Deps
	token string
	srv   *http.Server
}

// New creates the API server.
func New(deps Deps, token string) *Server {
	s := &Server{deps: deps, token: token}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/devices", s.devices)
	mux.HandleFunc("GET /api/device", s.device)
	mux.HandleFunc("POST /api/device", s.setDevice)
	mux.HandleFunc("GET /api/history", s.history)
	mux.HandleFunc("GET /api/timers", s.timers)
	mux.HandleFunc("DELETE /api/timers", s.cancelTimer)
	mux.HandleFunc("GET /api/scenes", s.scenes)
	mux.HandleFunc("POST /api/scenes/apply", s.applyScene)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/trace", s.trace)
	mux.HandleFunc("GET /api/why", s.why)
	mux.HandleFunc("GET /api/logs", s.logs)
	mux.HandleFunc("POST /api/reload", s.reload)
	mux.HandleFunc("GET /api/rooms", s.rooms)
	mux.HandleFunc("POST /api/rooms/set", s.roomSet)
	mux.HandleFunc("GET /api/modes", s.modes)
	mux.HandleFunc("POST /api/mode", s.setMode)
	mux.HandleFunc("POST /api/device/release", s.release)
	mux.HandleFunc("POST /api/run", s.run)
	mux.HandleFunc("POST /api/ai/generate", s.aiGenerate)
	mux.HandleFunc("POST /api/ai/apply", s.aiApply)
	mux.HandleFunc("GET /api/ai/proposals", s.aiProposals)
	mux.HandleFunc("POST /api/ai/explain", s.aiExplain)
	s.srv = &http.Server{Handler: s.auth(mux), ReadHeaderTimeout: 5 * time.Second}
	return s
}

// Start listens on addr in the background.
func (s *Server) Start(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("API server: %v", err)
		}
	}()
	logger.Info("Control API listening on %s", ln.Addr())
	return nil
}

// Stop shuts the server down.
func (s *Server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(ctx)
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			want := "Bearer " + s.token
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
				writeErr(w, http.StatusUnauthorized, errors.New("unauthorized"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func queryUint(r *http.Request, name string) uint64 {
	v, _ := strconv.ParseUint(r.URL.Query().Get(name), 10, 64)
	return v
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st := Status{
		Version: s.deps.Version,
		Started: s.deps.Started,
		Uptime:  time.Since(s.deps.Started).Truncate(time.Second).String(),
	}
	if s.deps.MQTTConnected != nil {
		st.MQTTConnected = s.deps.MQTTConnected()
	}
	if s.deps.Devices != nil {
		st.Devices = len(s.deps.Devices.ListDevices())
	}
	if s.deps.Scheduler != nil {
		st.Timers = len(s.deps.Scheduler.Timers())
	}
	if s.deps.Scenes != nil {
		st.Scenes = len(s.deps.Scenes.List())
	}
	st.AI = s.deps.AI.Model()
	if s.deps.Modes != nil {
		st.Mode = s.deps.Modes.Current()
	}
	writeJSON(w, st)
}

func (s *Server) deviceWithState(d *types.Device) Device {
	state, _ := s.deps.Devices.Get(d.ID)
	if state == nil {
		state = map[string]interface{}{}
	}
	dev := Device{ID: d.ID, Name: d.Name, Type: d.Type, State: state}
	if m, ok := s.deps.Devices.(Manual); ok {
		if until, active := m.ManualUntil(d.ID); active {
			dev.ManualUntil = &until
		}
	}
	return dev
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request) {
	list := s.deps.Devices.ListDevices()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	out := make([]Device, 0, len(list))
	for _, d := range list {
		out = append(out, s.deviceWithState(d))
	}
	writeJSON(w, out)
}

func (s *Server) findDevice(id string) *types.Device {
	for _, d := range s.deps.Devices.ListDevices() {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (s *Server) device(w http.ResponseWriter, r *http.Request) {
	d := s.findDevice(r.URL.Query().Get("id"))
	if d == nil {
		writeErr(w, http.StatusNotFound, errors.New("device not found"))
		return
	}
	detail := DeviceDetail{Device: s.deviceWithState(d), Stats: map[string]history.Stats{}}
	store := s.deps.Devices.History()
	now := time.Now()
	for _, attr := range store.Attributes(d.ID) {
		if st, ok := history.Compute(store.Query(d.ID, attr, time.Hour, now)); ok {
			detail.Stats[attr] = st
		}
	}
	writeJSON(w, detail)
}

func (s *Server) setDevice(w http.ResponseWriter, r *http.Request) {
	var attrs map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&attrs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	id := r.URL.Query().Get("id")
	if s.unavailable(w, s.deps.Home == nil) {
		return
	}
	if err := s.deps.Home.Set(home.Origin{Script: "console", Human: true}, id, attrs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	window := time.Hour
	if sec, err := strconv.ParseFloat(q.Get("seconds"), 64); err == nil && sec > 0 {
		window = time.Duration(sec * float64(time.Second))
	}
	pts := s.deps.Devices.History().Query(q.Get("id"), q.Get("attr"), window, time.Now())
	st, _ := history.Compute(pts)
	writeJSON(w, map[string]interface{}{"points": pts, "stats": st})
}

func (s *Server) timers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.deps.Scheduler.Timers())
}

func (s *Server) cancelTimer(w http.ResponseWriter, r *http.Request) {
	if !s.deps.Scheduler.RemoveTimer(r.URL.Query().Get("id")) {
		writeErr(w, http.StatusNotFound, errors.New("timer not found"))
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) scenes(w http.ResponseWriter, r *http.Request) {
	out := make([]*scenes.Scene, 0)
	for _, n := range s.deps.Scenes.List() {
		if sc, ok := s.deps.Scenes.Get(n); ok {
			out = append(out, sc)
		}
	}
	writeJSON(w, out)
}

func (s *Server) applyScene(w http.ResponseWriter, r *http.Request) {
	if s.unavailable(w, s.deps.Home == nil) {
		return
	}
	if err := s.deps.Home.ApplyScene(home.Origin{Script: "console", Human: true}, r.URL.Query().Get("name")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.deps.Journal.Since(queryUint(r, "since"), 500))
}

func (s *Server) trace(w http.ResponseWriter, r *http.Request) {
	tr, ok := s.deps.Journal.Trace(queryUint(r, "id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("event is no longer in the journal"))
		return
	}
	writeJSON(w, tr)
}

// why traces the latest change of a device (optionally of one attribute).
func (s *Server) why(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	e, ok := s.deps.Journal.LastChange(q.Get("device"), q.Get("attr"))
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("no recorded changes for this device"))
		return
	}
	tr, _ := s.deps.Journal.Trace(e.Seq)
	writeJSON(w, tr)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, logger.Recent(queryUint(r, "since"), 500))
}

func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Reload(); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	script := r.URL.Query().Get("script")
	event := &types.Event{
		Source:    "console",
		Type:      "run",
		Data:      map[string]interface{}{},
		Timestamp: time.Now(),
	}
	if err := s.deps.RunScript(script, event); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func aiStatus(err error) int {
	if errors.Is(err, ai.ErrDisabled) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func (s *Server) aiGenerate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.deps.AI.Generate(r.Context(), req.Prompt)
	if err != nil {
		writeErr(w, aiStatus(err), err)
		return
	}
	writeJSON(w, p)
}

func (s *Server) aiApply(w http.ResponseWriter, r *http.Request) {
	written, err := s.deps.AI.Apply(r.URL.Query().Get("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	logger.Info("AI automation applied: %v", written)
	writeJSON(w, map[string]interface{}{"written": written})
}

func (s *Server) aiProposals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.deps.AI.Proposals())
}

func (s *Server) aiExplain(w http.ResponseWriter, r *http.Request) {
	tr, ok := s.deps.Journal.Trace(queryUint(r, "id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("event is no longer in the journal"))
		return
	}
	text, err := s.deps.AI.Explain(r.Context(), tr)
	if err != nil {
		writeErr(w, aiStatus(err), err)
		return
	}
	writeJSON(w, map[string]string{"text": text})
}

func (s *Server) rooms(w http.ResponseWriter, r *http.Request) {
	out := make([]Room, 0)
	if s.unavailable(w, s.deps.Rooms == nil) {
		return
	}
	for _, name := range s.deps.Rooms.List() {
		ids, _ := s.deps.Rooms.Devices(name)
		out = append(out, Room{Name: name, Devices: ids})
	}
	writeJSON(w, out)
}

// roomSet: POST /api/rooms/set?name=kitchen with a JSON body of attributes.
func (s *Server) roomSet(w http.ResponseWriter, r *http.Request) {
	var attrs map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&attrs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if s.unavailable(w, s.deps.Home == nil) {
		return
	}
	sent, _, err := s.deps.Home.RoomSet(home.Origin{Script: "console", Human: true}, r.URL.Query().Get("name"), attrs)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]int{"sent": sent})
}

func (s *Server) modes(w http.ResponseWriter, r *http.Request) {
	if s.unavailable(w, s.deps.Modes == nil) {
		return
	}
	writeJSON(w, Modes{Current: s.deps.Modes.Current(), Modes: s.deps.Modes.List()})
}

func (s *Server) setMode(w http.ResponseWriter, r *http.Request) {
	if s.unavailable(w, s.deps.Home == nil) {
		return
	}
	if err := s.deps.Home.SetMode(home.Origin{Script: "console", Human: true}, r.URL.Query().Get("name")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) release(w http.ResponseWriter, r *http.Request) {
	if m, ok := s.deps.Devices.(Manual); ok {
		m.ReleaseManual(r.URL.Query().Get("id"))
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) unavailable(w http.ResponseWriter, missing bool) bool {
	if missing {
		writeErr(w, http.StatusServiceUnavailable, errors.New("not available"))
	}
	return missing
}
