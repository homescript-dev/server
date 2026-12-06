package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"homescript-server/internal/ai"
	"homescript-server/internal/events"
	"homescript-server/internal/logger"
	"homescript-server/internal/scenes"
	"homescript-server/internal/scheduler"
)

// Client talks to the control API.
type Client struct {
	base   string
	token  string
	http   *http.Client
	slowHC *http.Client // AI requests can take minutes
}

// NewClient creates a client for addr ("host:port" or a URL).
func NewClient(addr, token string) *Client {
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return &Client{
		base:   strings.TrimRight(addr, "/"),
		token:  token,
		http:   &http.Client{Timeout: 5 * time.Second},
		slowHC: &http.Client{Timeout: 10 * time.Minute},
	}
}

func (c *Client) do(method, path string, query url.Values, body, out interface{}) error {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.http
	if strings.HasPrefix(path, "/api/ai/") {
		hc = c.slowHC
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return fmt.Errorf("%s", e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Status() (st Status, err error) {
	err = c.do("GET", "/api/status", nil, nil, &st)
	return
}

func (c *Client) Devices() (out []Device, err error) {
	err = c.do("GET", "/api/devices", nil, nil, &out)
	return
}

func (c *Client) Device(id string) (out DeviceDetail, err error) {
	err = c.do("GET", "/api/device", url.Values{"id": {id}}, nil, &out)
	return
}

func (c *Client) SetDevice(id string, attrs map[string]interface{}) error {
	return c.do("POST", "/api/device", url.Values{"id": {id}}, attrs, nil)
}

func (c *Client) Timers() (out []scheduler.TimerInfo, err error) {
	err = c.do("GET", "/api/timers", nil, nil, &out)
	return
}

func (c *Client) CancelTimer(id string) error {
	return c.do("DELETE", "/api/timers", url.Values{"id": {id}}, nil, nil)
}

func (c *Client) Scenes() (out []scenes.Scene, err error) {
	err = c.do("GET", "/api/scenes", nil, nil, &out)
	return
}

func (c *Client) ApplyScene(name string) error {
	return c.do("POST", "/api/scenes/apply", url.Values{"name": {name}}, nil, nil)
}

func (c *Client) Events(since uint64) (out []events.JournalEntry, err error) {
	err = c.do("GET", "/api/events", url.Values{"since": {fmt.Sprint(since)}}, nil, &out)
	return
}

func (c *Client) Trace(id uint64) (out events.Trace, err error) {
	err = c.do("GET", "/api/trace", url.Values{"id": {fmt.Sprint(id)}}, nil, &out)
	return
}

func (c *Client) Why(device string) (out events.Trace, err error) {
	err = c.do("GET", "/api/why", url.Values{"device": {device}}, nil, &out)
	return
}

func (c *Client) Generate(prompt string) (out ai.Proposal, err error) {
	err = c.do("POST", "/api/ai/generate", nil, map[string]string{"prompt": prompt}, &out)
	return
}

func (c *Client) ApplyProposal(id string) (written []string, err error) {
	var out struct {
		Written []string `json:"written"`
	}
	err = c.do("POST", "/api/ai/apply", url.Values{"id": {id}}, nil, &out)
	return out.Written, err
}

func (c *Client) Explain(eventID uint64) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	err := c.do("POST", "/api/ai/explain", url.Values{"id": {fmt.Sprint(eventID)}}, nil, &out)
	return out.Text, err
}

func (c *Client) Rooms() (out []Room, err error) {
	err = c.do("GET", "/api/rooms", nil, nil, &out)
	return
}

func (c *Client) RoomSet(name string, attrs map[string]interface{}) error {
	return c.do("POST", "/api/rooms/set", url.Values{"name": {name}}, attrs, nil)
}

func (c *Client) Modes() (out Modes, err error) {
	err = c.do("GET", "/api/modes", nil, nil, &out)
	return
}

func (c *Client) SetMode(name string) error {
	return c.do("POST", "/api/mode", url.Values{"name": {name}}, nil, nil)
}

func (c *Client) Release(id string) error {
	return c.do("POST", "/api/device/release", url.Values{"id": {id}}, nil, nil)
}

func (c *Client) Logs(since uint64) (out []logger.Entry, err error) {
	err = c.do("GET", "/api/logs", url.Values{"since": {fmt.Sprint(since)}}, nil, &out)
	return
}

func (c *Client) Reload() error {
	return c.do("POST", "/api/reload", nil, nil, nil)
}

func (c *Client) RunScript(script string) error {
	return c.do("POST", "/api/run", url.Values{"script": {script}}, nil, nil)
}
