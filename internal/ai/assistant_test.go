package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"homescript-server/internal/events"
	"homescript-server/internal/scenes"
	"homescript-server/internal/types"
)

type fakeDevices struct{}

func (fakeDevices) ListDevices() []*types.Device {
	return []*types.Device{
		{ID: "hall_motion", Type: "binary", Attributes: []string{"occupancy"}},
		{ID: "hall_light", Type: "light", Attributes: []string{"state", "brightness"}},
	}
}
func (fakeDevices) Get(id string) (map[string]interface{}, error) {
	return map[string]interface{}{"state": "OFF", "linkquality": 90.0}, nil
}

// scripted returns canned replies and records the requests.
type scripted struct {
	replies []string
	reqs    []Request
}

func (s *scripted) Name() string { return "fake" }
func (s *scripted) Complete(_ context.Context, r Request) (string, error) {
	s.reqs = append(s.reqs, r)
	reply := s.replies[0]
	s.replies = s.replies[1:]
	return reply, nil
}

func reply(t *testing.T, files map[string]string) string {
	t.Helper()
	g := map[string]any{"summary": "s", "notes": ""}
	var fs []map[string]string
	for p, c := range files {
		fs = append(fs, map[string]string{"path": p, "content": c})
	}
	g["files"] = fs
	b, _ := json.Marshal(g)
	return "```json\n" + string(b) + "\n```"
}

func TestGenerateRetriesOnProblemsAndApplies(t *testing.T) {
	dir := t.TempDir()
	script := "events/device/hall_motion/occupancy/light.lua"
	existing := filepath.Join(dir, filepath.FromSlash(script))
	_ = os.MkdirAll(filepath.Dir(existing), 0755)
	_ = os.WriteFile(existing, []byte("-- old"), 0644)

	p := &scripted{replies: []string{
		reply(t, map[string]string{script: "if event.data.occupancy then device.set(\"hall_lamp\", {state = \"ON\"}) end"}), // unknown device
		reply(t, map[string]string{script: "if event.data.occupancy then"}),                                                 // syntax error
		reply(t, map[string]string{
			script:              "if event.data.occupancy then device.set(\"hall_light\", {state = \"ON\"}) end",
			"scenes/night.yaml": "devices:\n  hall_light: {state: \"OFF\"}\n",
		}),
	}}
	sm := scenes.New(filepath.Join(dir, "scenes"))
	a := New(p, dir, fakeDevices{}, sm, "")

	prop, err := a.Generate(context.Background(), "turn on the hall light on motion")
	if err != nil {
		t.Fatal(err)
	}
	if prop.Attempts != 3 || len(p.reqs) != 3 {
		t.Fatalf("attempts = %d, requests = %d", prop.Attempts, len(p.reqs))
	}
	last := p.reqs[2].Messages[len(p.reqs[2].Messages)-1].Content
	if !strings.Contains(last, "syntax error") {
		t.Errorf("retry message lacks the error: %s", last)
	}
	if !strings.Contains(p.reqs[1].Messages[2].Content, `unknown device id "hall_lamp"`) {
		t.Errorf("first retry: %s", p.reqs[1].Messages[2].Content)
	}
	sys := p.reqs[0].System
	if !strings.Contains(sys, "`hall_light`") || strings.Contains(sys, "linkquality") || !strings.Contains(sys, script) {
		t.Errorf("system prompt lacks home context")
	}

	var lightFile File
	for _, f := range prop.Files {
		if f.Path == script {
			lightFile = f
		}
	}
	if !lightFile.Exists || lightFile.Old != "-- old" {
		t.Fatalf("existing file not detected: %+v", lightFile)
	}

	written, err := a.Apply(prop.ID)
	if err != nil || len(written) != 2 {
		t.Fatalf("apply: %v %v", written, err)
	}
	got, _ := os.ReadFile(existing)
	if !strings.Contains(string(got), "hall_light") {
		t.Errorf("script not written: %s", got)
	}
	baks, _ := filepath.Glob(existing + ".bak-*")
	if len(baks) != 1 {
		t.Errorf("backup missing: %v", baks)
	}
	if names := sm.List(); len(names) != 1 || names[0] != "night" {
		t.Errorf("scene not loaded: %v", names)
	}
}

func TestGenerateRejectsPathsOutsideConfig(t *testing.T) {
	bad := []string{"../etc/passwd.lua", "/tmp/x.lua", "lib/x.lua", "events/device/hall_light/x.txt"}
	for _, path := range bad {
		p := &scripted{replies: []string{
			reply(t, map[string]string{path: "x = 1"}),
			reply(t, map[string]string{path: "x = 1"}),
			reply(t, map[string]string{path: "x = 1"}),
		}}
		a := New(p, t.TempDir(), fakeDevices{}, nil, "")
		if _, err := a.Generate(context.Background(), "x"); err == nil {
			t.Errorf("path %q accepted", path)
		}
	}
}

func TestDisabled(t *testing.T) {
	a := New(nil, t.TempDir(), fakeDevices{}, nil, "")
	if _, err := a.Generate(context.Background(), "x"); err != ErrDisabled {
		t.Fatalf("err = %v", err)
	}
	if _, err := a.Explain(context.Background(), events.Trace{}); err != ErrDisabled {
		t.Fatalf("err = %v", err)
	}
}

func TestLocalProviderOpenAICompatible(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad request "+r.URL.Path, 400)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Sure! {\"ok\": true}"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	l := NewLocal(srv.URL+"/v1/", "qwen", "k")
	out, err := l.Complete(context.Background(), Request{System: "sys", Messages: []Message{{Role: "user", Content: "hi"}}, Schema: map[string]any{"type": "object"}})
	if err != nil {
		t.Fatal(err)
	}
	if extractJSON(out) != `{"ok": true}` {
		t.Errorf("extract = %q", extractJSON(out))
	}
	msgs := got["messages"].([]any)
	if got["model"] != "qwen" || len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || got["response_format"] == nil {
		t.Errorf("request = %v", got)
	}
}

func TestValidateLinksModesRooms(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scenes"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenes", "evening.yaml"), []byte("devices: {}"), 0644); err != nil {
		t.Fatal(err)
	}
	a := New(nil, dir, fakeDevices{}, nil, "")
	known := map[string]bool{"motion": true, "lamp": true}
	ok := generated{Files: []genFile{
		{Path: "events/device/motion/occupancy/true", Content: "../../../../scenes/evening.yaml"},
		{Path: "events/device/motion/occupancy/night", Content: `..\..\..\..\modes\night`},
		{Path: "modes/night/enter/10-evening", Content: "../../../scenes/evening.yaml\n"},
		{Path: "modes/night/events/device/lamp/state/off.lua", Content: "log.info('x')"},
		{Path: "rooms/kitchen/lamp", Content: ""},
		{Path: "rooms/downstairs/kitchen", Content: "../kitchen"},
	}}
	for _, f := range ok.Files {
		if p := a.validateFile(f.Path, f.Content, known, ok); len(p) > 0 {
			t.Errorf("%s: unexpected problems %v", f.Path, p)
		}
	}
	bad := map[string]string{
		"events/device/motion/occupancy/x":    "../../../../scenes/nope.yaml",
		"events/device/motion/occupancy/y":    "/etc/passwd",
		"events/device/motion/occupancy/z":    "../../../../../outside",
		"events/device/motion/occupancy/a.sh": "echo",
		"rooms/kitchen/fridge":                "",
		"rooms/kitchen/up":                    "../../scenes/evening.yaml",
		"devices.yaml":                        "x",
	}
	for path, content := range bad {
		if p := a.validateFile(path, content, known, ok); len(p) == 0 {
			t.Errorf("%s accepted", path)
		}
	}
}
