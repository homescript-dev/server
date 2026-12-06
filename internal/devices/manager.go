package devices

import (
	"encoding/json"
	"fmt"
	"homescript-server/internal/history"
	"homescript-server/internal/logger"
	"homescript-server/internal/types"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Manager manages smart home devices
type Manager struct {
	client    mqtt.Client
	devices   map[string]*types.Device
	states    map[string]map[string]interface{}
	haManager *HADeviceManager
	history   *history.Store
	mu        sync.RWMutex

	listenersMu sync.RWMutex
	listeners   []func(id string, state map[string]interface{})

	manualMu      sync.Mutex
	manualUntil   map[string]time.Time
	manualDefault time.Duration
}

// ControlAttributes are attributes a person changes by hand; a manual
// change of one of them starts the manual override.
var ControlAttributes = map[string]bool{
	"state": true, "brightness": true, "color_temp": true, "color": true,
	"position": true, "tilt": true, "temperature": true, "hvac_mode": true,
	"fan_mode": true, "preset_mode": true, "percentage": true,
}

// SetManualDefault sets the default manual override duration (0 disables).
func (m *Manager) SetManualDefault(d time.Duration) {
	m.manualMu.Lock()
	defer m.manualMu.Unlock()
	m.manualDefault = d
}

// manualDuration returns the override duration for a device.
func (m *Manager) manualDuration(id string) time.Duration {
	m.mu.RLock()
	dev := m.devices[id]
	m.mu.RUnlock()
	m.manualMu.Lock()
	d := m.manualDefault
	m.manualMu.Unlock()
	if dev != nil && dev.ManualOverride != "" {
		switch strings.ToLower(strings.TrimSpace(dev.ManualOverride)) {
		case "off", "0", "false", "no":
			return 0
		}
		if v, err := time.ParseDuration(dev.ManualOverride); err == nil {
			return v
		}
	}
	return d
}

// MarkManual records a manual change at t and returns until when scripts
// leave the device alone (zero if override is disabled for it).
func (m *Manager) MarkManual(id string, t time.Time) time.Time {
	d := m.manualDuration(id)
	if d <= 0 {
		return time.Time{}
	}
	until := t.Add(d)
	m.manualMu.Lock()
	defer m.manualMu.Unlock()
	m.manualUntil[id] = until
	return until
}

// ManualUntil reports whether a manual override is active for the device.
func (m *Manager) ManualUntil(id string) (time.Time, bool) {
	m.manualMu.Lock()
	defer m.manualMu.Unlock()
	until, ok := m.manualUntil[id]
	if !ok {
		return time.Time{}, false
	}
	if time.Now().After(until) {
		delete(m.manualUntil, id)
		return time.Time{}, false
	}
	return until, true
}

// ReleaseManual ends a manual override.
func (m *Manager) ReleaseManual(id string) {
	m.manualMu.Lock()
	defer m.manualMu.Unlock()
	delete(m.manualUntil, id)
}

// New creates a new device manager
func New(client mqtt.Client, devices []*types.Device) *Manager {
	m := &Manager{
		client:    client,
		devices:   make(map[string]*types.Device),
		states:    make(map[string]map[string]interface{}),
		haManager: NewHADeviceManager(client),
		history:   history.New(24*time.Hour, 5000),

		manualUntil:   make(map[string]time.Time),
		manualDefault: 30 * time.Minute,
	}

	for _, dev := range devices {
		m.devices[dev.ID] = dev
		m.states[dev.ID] = make(map[string]interface{})
	}

	return m
}

// SetClient updates the MQTT client reference
func (m *Manager) SetClient(client mqtt.Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.client = client
	m.haManager.SetClient(client)
}

// GetHAManager returns the HA device manager
func (m *Manager) GetHAManager() *HADeviceManager {
	return m.haManager
}

// Get retrieves current state of a device
func (m *Manager) Get(id string) (map[string]interface{}, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	state, ok := m.states[id]
	if !ok {
		return nil, fmt.Errorf("device not found: %s", id)
	}

	// Return a copy
	result := make(map[string]interface{})
	for k, v := range state {
		result[k] = v
	}
	return result, nil
}

// Set updates device state by publishing to MQTT
func (m *Manager) Set(id string, attrs map[string]interface{}) error {
	m.mu.RLock()
	dev, ok := m.devices[id]
	client := m.client
	m.mu.RUnlock()

	if !ok {
		return fmt.Errorf("device not found: %s", id)
	}

	// Check MQTT connection status
	if !client.IsConnected() {
		logger.Warn("MQTT client not connected when trying to set device %s", id)
		return fmt.Errorf("MQTT client not connected")
	}

	// Delegate to HADeviceManager if this is an HA device
	if m.haManager.IsHADevice(id) {
		return m.haManager.Set(id, attrs)
	}

	// Special handling for Frigate cameras - each attribute needs separate topic
	if dev.Type == "camera" && dev.Vendor == "Frigate NVR" {
		// Frigate requires publishing to frigate/{camera}/{attribute}/set
		// CommandTopic is like "frigate/CameraName"
		for attr, value := range attrs {
			topic := fmt.Sprintf("%s/%s/set", dev.MQTT.CommandTopic, attr)

			// Convert value to string (Frigate expects "ON"/"OFF" or numeric strings)
			var payload []byte
			switch v := value.(type) {
			case string:
				payload = []byte(v)
			case bool:
				if v {
					payload = []byte("ON")
				} else {
					payload = []byte("OFF")
				}
			case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
				payload = []byte(fmt.Sprintf("%d", v))
			case float32, float64:
				payload = []byte(fmt.Sprintf("%v", v))
			default:
				payload = []byte(fmt.Sprintf("%v", v))
			}

			logger.Debug("Publishing to Frigate topic %s: %s", topic, string(payload))

			token := client.Publish(topic, 0, false, payload)
			if !token.WaitTimeout(5 * time.Second) {
				return fmt.Errorf("publish timeout for %s after 5 seconds", attr)
			}
			if token.Error() != nil {
				return fmt.Errorf("failed to publish %s: %w", attr, token.Error())
			}
		}

		logger.Debug("Successfully set Frigate camera %s: %v", id, attrs)
		return nil
	}

	// Default behavior for non-Frigate devices - publish JSON to single command topic
	payload, err := json.Marshal(attrs)
	if err != nil {
		return fmt.Errorf("failed to marshal payload: %w", err)
	}

	logger.Debug("Publishing to %s: %s", dev.MQTT.CommandTopic, string(payload))

	token := client.Publish(dev.MQTT.CommandTopic, 0, false, payload)

	// Wait with timeout
	if !token.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("publish timeout after 5 seconds")
	}

	if token.Error() != nil {
		return fmt.Errorf("failed to publish: %w", token.Error())
	}

	logger.Debug("Successfully set device %s: %v", id, attrs)
	return nil
}

// History returns the numeric attribute history store.
func (m *Manager) History() *history.Store {
	return m.history
}

// OnStateChange registers a listener called after every state update with
// a copy of the device's full state. Listeners must not block.
func (m *Manager) OnStateChange(fn func(id string, state map[string]interface{})) {
	m.listenersMu.Lock()
	defer m.listenersMu.Unlock()
	m.listeners = append(m.listeners, fn)
}

// UpdateState merges state into the cached state of a device and returns
// the previous values of the updated attributes (missing ones are absent).
func (m *Manager) UpdateState(id string, state map[string]interface{}) map[string]interface{} {
	now := time.Now()
	m.mu.Lock()
	if _, ok := m.devices[id]; !ok {
		m.mu.Unlock()
		return nil
	}

	if m.states[id] == nil {
		m.states[id] = make(map[string]interface{})
	}

	previous := make(map[string]interface{}, len(state))
	for k, v := range state {
		if old, ok := m.states[id][k]; ok {
			previous[k] = old
		}
		m.states[id][k] = v
		m.history.Record(id, k, v, now)
	}

	full := make(map[string]interface{}, len(m.states[id]))
	for k, v := range m.states[id] {
		full[k] = v
	}
	m.mu.Unlock()

	m.listenersMu.RLock()
	listeners := m.listeners
	m.listenersMu.RUnlock()
	for _, fn := range listeners {
		fn(id, full)
	}

	return previous
}

// Reload replaces the device list (e.g. after devices.yaml changed).
// Cached state is kept for devices that still exist.
func (m *Manager) Reload(devices []*types.Device) (added, removed int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	newDevices := make(map[string]*types.Device, len(devices))
	newStates := make(map[string]map[string]interface{}, len(devices))
	for _, dev := range devices {
		newDevices[dev.ID] = dev
		if st, ok := m.states[dev.ID]; ok {
			newStates[dev.ID] = st
		} else {
			newStates[dev.ID] = make(map[string]interface{})
			added++
		}
	}
	for id := range m.devices {
		if _, ok := newDevices[id]; !ok {
			removed++
			m.history.Forget(id)
		}
	}

	m.devices = newDevices
	m.states = newStates
	return added, removed
}

// GetDevice retrieves device configuration
func (m *Manager) GetDevice(id string) (*types.Device, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	dev, ok := m.devices[id]
	return dev, ok
}

// ListDevices returns all devices
func (m *Manager) ListDevices() []*types.Device {
	m.mu.RLock()
	defer m.mu.RUnlock()

	devices := make([]*types.Device, 0, len(m.devices))
	for _, dev := range m.devices {
		devices = append(devices, dev)
	}
	return devices
}

// Controllable reports whether the server can send commands to the device.
func (m *Manager) Controllable(id string) bool {
	m.mu.RLock()
	dev := m.devices[id]
	m.mu.RUnlock()
	if dev == nil {
		return false
	}
	return dev.MQTT.CommandTopic != "" || m.haManager.IsHADevice(id)
}
