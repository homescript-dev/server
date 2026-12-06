package mqtt

import (
	"encoding/json"
	"fmt"
	"homescript-server/internal/devices"
	"homescript-server/internal/events"
	"homescript-server/internal/logger"
	"homescript-server/internal/types"
	"io"
	"log"
	"reflect"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Client wraps MQTT client with event routing
type Client struct {
	client        mqtt.Client
	router        *events.Router
	deviceManager *devices.Manager
	brokerURL     string

	subMu      sync.Mutex
	subscribed map[string]bool // device state topics currently subscribed
}

// Config holds MQTT connection configuration
type Config struct {
	Broker   string
	ClientID string
	Username string
	Password string
}

// tokenTimeout bounds every wait on an MQTT token.
const tokenTimeout = 10 * time.Second

// NewClient creates a client, sets its routing and connects.
func NewClient(cfg Config, router *events.Router, dm *devices.Manager) (*Client, error) {
	c := New(cfg)
	c.SetRouting(router, dm)
	if err := c.Connect(); err != nil {
		return nil, err
	}
	return c, nil
}

// New creates an MQTT client without connecting. Use SetRouting before
// Connect so that subscriptions made on connect route events.
func New(cfg Config) *Client {
	// Disable MQTT library internal logging (we'll handle it ourselves)
	mqtt.ERROR = log.New(io.Discard, "", 0)
	mqtt.CRITICAL = log.New(io.Discard, "", 0)
	mqtt.WARN = log.New(io.Discard, "", 0)

	// Ensure broker URL has a scheme
	brokerURL := cfg.Broker
	if !strings.Contains(brokerURL, "://") {
		brokerURL = "tcp://" + brokerURL
	}

	mqttClient := &Client{
		brokerURL:  brokerURL,
		subscribed: make(map[string]bool),
	}

	opts := mqtt.NewClientOptions()

	opts.AddBroker(brokerURL)
	opts.SetClientID(cfg.ClientID)

	if cfg.Username != "" {
		opts.SetUsername(cfg.Username)
		opts.SetPassword(cfg.Password)
	}

	opts.SetAutoReconnect(true)
	opts.SetMaxReconnectInterval(60 * time.Second)
	opts.SetConnectTimeout(10 * time.Second)
	opts.SetWriteTimeout(10 * time.Second)
	opts.SetPingTimeout(10 * time.Second)
	opts.SetKeepAlive(60 * time.Second)
	// Clean session: subscriptions are re-established in OnConnect. A
	// persistent session with a per-start client ID would leave an orphaned
	// session on the broker after every restart.
	opts.SetCleanSession(true)

	// paho runs OnConnect in its own goroutine, so blocking here is fine.
	opts.OnConnect = func(c mqtt.Client) {
		logger.Info("MQTT connected")

		if mqttClient.deviceManager != nil {
			if err := mqttClient.SubscribeToDevices(); err != nil {
				logger.Error("Failed to subscribe to devices: %v", err)
			} else {
				logger.Info("Subscribed to all devices")
			}
		}
	}

	opts.OnConnectionLost = func(c mqtt.Client, err error) {
		logger.Error("MQTT connection lost: %v", err)
		logger.Info("Auto-reconnect is enabled, will attempt to reconnect...")
	}

	opts.OnReconnecting = func(c mqtt.Client, opts *mqtt.ClientOptions) {
		logger.Info("Reconnecting to MQTT broker...")
	}

	mqttClient.client = mqtt.NewClient(opts)
	return mqttClient
}

// SetRouting sets the event router and device manager. Must be called
// before Connect.
func (c *Client) SetRouting(router *events.Router, dm *devices.Manager) {
	c.router = router
	c.deviceManager = dm
}

// Connect connects to the broker.
func (c *Client) Connect() error {
	logger.Debug("Connecting to MQTT broker at %s...", c.brokerURL)
	token := c.client.Connect()

	if !token.WaitTimeout(15 * time.Second) {
		return fmt.Errorf("connection timeout after 15 seconds")
	}

	if token.Error() != nil {
		return fmt.Errorf("failed to connect to MQTT: %w", token.Error())
	}

	logger.Debug("MQTT connection established successfully")
	return nil
}

// waitToken waits for a token with a bounded timeout.
func waitToken(token mqtt.Token) error {
	if !token.WaitTimeout(tokenTimeout) {
		return fmt.Errorf("timed out after %v", tokenTimeout)
	}
	return token.Error()
}

// SubscribeToDevices (re)subscribes to the state topics of all devices
// and unsubscribes topics of devices that no longer exist. Safe to call
// again after the device list was reloaded.
func (c *Client) SubscribeToDevices() error {
	c.subMu.Lock()
	defer c.subMu.Unlock()

	desired := make(map[string]*types.Device)
	for _, dev := range c.deviceManager.ListDevices() {
		// Skip devices without state_topic (some HA devices may not have it)
		if dev.MQTT.StateTopic == "" {
			logger.Debug("Skipping device %s: no state_topic configured", dev.ID)
			continue
		}
		desired[dev.MQTT.StateTopic] = dev
	}

	for topic := range c.subscribed {
		if _, ok := desired[topic]; ok {
			continue
		}
		if err := waitToken(c.client.Unsubscribe(topic)); err != nil {
			logger.Warn("Failed to unsubscribe from %s: %v", topic, err)
			continue
		}
		delete(c.subscribed, topic)
		logger.Debug("Unsubscribed from removed device topic %s", topic)
	}

	failed := 0
	for topic, dev := range desired {
		// Subscribing again replaces the handler, so it always points at the
		// current device definition.
		if err := waitToken(c.client.Subscribe(topic, 0, c.makeDeviceHandler(dev))); err != nil {
			logger.Warn("Failed to subscribe to %s: %v", topic, err)
			failed++
			continue
		}
		c.subscribed[topic] = true
		logger.Debug("Subscribed to device: %s (%s)", dev.ID, topic)
	}

	if failed > 0 {
		return fmt.Errorf("failed to subscribe to %d device topic(s)", failed)
	}
	return nil
}

// IsConnected reports whether the broker connection is up.
func (c *Client) IsConnected() bool {
	return c.client.IsConnectionOpen()
}

func (c *Client) makeDeviceHandler(dev *types.Device) mqtt.MessageHandler {
	return func(client mqtt.Client, msg mqtt.Message) {
		payload := msg.Payload()
		topic := msg.Topic()

		// Check for JPEG snapshots (binary data starting with 0xFF 0xD8)
		if len(payload) > 2 && payload[0] == 0xFF && payload[1] == 0xD8 {
			// This is a JPEG snapshot from Frigate
			if dev.Type == "camera" && dev.Vendor == "Frigate NVR" {
				c.handleFrigateSnapshot(dev, topic, payload)
			} else {
				logger.Debug("Skipping binary message from %s (size: %d bytes)", dev.ID, len(payload))
			}
			return
		}

		// Skip other large binary data
		if len(payload) > 10000 {
			logger.Debug("Skipping large message from %s (size: %d bytes)", dev.ID, len(payload))
			return
		}

		var state map[string]interface{}

		// Try to parse as JSON first
		if err := json.Unmarshal(payload, &state); err != nil {
			// Not JSON - check if it's a simple value (Frigate publishes ON/OFF, numbers, etc)
			payloadStr := string(payload)

			// Extract attribute name from topic
			// For Frigate: frigate/CameraName/attribute/state -> attribute
			// For Zigbee2MQTT: just use the whole message as-is
			if dev.Type == "camera" && dev.Vendor == "Frigate NVR" {
				// Parse Frigate topic: frigate/CameraName/attribute/state
				parts := strings.Split(topic, "/")
				if len(parts) >= 3 {
					attr := parts[2] // attribute name

					// Create state with single attribute
					state = map[string]interface{}{
						attr: payloadStr,
					}

					logger.Debug("Parsed Frigate simple value: %s = %s", attr, payloadStr)
				} else {
					logger.Debug("Skipping unknown Frigate topic format: %s", topic)
					return
				}
			} else {
				// For non-Frigate devices, skip non-JSON messages
				logger.Debug("Skipping non-JSON message from %s: %v", dev.ID, err)
				return
			}
		}

		// Update device state if device manager is available
		var previous map[string]interface{}
		if c.deviceManager != nil {
			previous = c.deviceManager.UpdateState(dev.ID, state)
		}

		// Route events only if router is available
		if c.router == nil {
			return
		}

		// Create events for each changed attribute
		for attr, value := range state {
			// Skip non-attribute fields
			if attr == "linkquality" || attr == "last_seen" {
				continue
			}

			prev, hadPrev := previous[attr]
			changed := !hadPrev || !reflect.DeepEqual(prev, value)
			event := &types.Event{
				Source:    "device",
				Type:      "state_change",
				Device:    dev.ID,
				Attribute: attr,
				Topic:     msg.Topic(),
				Data: map[string]interface{}{
					attr: value,
				},
				Timestamp: time.Now(),
				Previous:  prev,
				Changed:   changed,
			}
			// Was this change caused by a command we sent?
			var cmd *events.Command
			if changed && c.router != nil {
				if cmd = c.router.Journal().Attribute(dev.ID, attr, value, event.Timestamp); cmd != nil {
					event.CauseID = cmd.EventID
					event.CauseCommand = cmd.Seq
					event.CauseScript = cmd.Script
				}
			}
			// A person changed it (by hand or via a human command): give
			// them priority over automations for a while.
			if changed && hadPrev && devices.ControlAttributes[attr] && (cmd == nil || cmd.Human) &&
				c.deviceManager != nil && c.deviceManager.Controllable(dev.ID) {
				event.Manual = true
				if until := c.deviceManager.MarkManual(dev.ID, event.Timestamp); !until.IsZero() {
					logger.Info("%s.%s changed by hand: automations pause until %s", dev.ID, attr, until.Format("15:04"))
				}
			}

			// Copy all state data to event
			for k, v := range state {
				if k != attr {
					event.Data[k] = v
				}
			}

			c.router.RouteEvent(event)
		}

		// Note: We don't create a general MQTT event for device messages
		// to avoid duplicate script execution. Device-specific scripts
		// are already triggered above. If you need raw MQTT handling,
		// subscribe to the topic directly with SubscribeToTopic().
	}
}

// SubscribeToTopic subscribes to a specific MQTT topic
func (c *Client) SubscribeToTopic(topic string) error {
	handler := func(client mqtt.Client, msg mqtt.Message) {
		var data map[string]interface{}
		if err := json.Unmarshal(msg.Payload(), &data); err != nil {
			// If not JSON, use raw payload
			data = map[string]interface{}{
				"payload": string(msg.Payload()),
			}
		}

		// Route event only if router is available
		if c.router == nil {
			return
		}

		event := &types.Event{
			Source:    "mqtt",
			Type:      "message",
			Topic:     msg.Topic(),
			Data:      data,
			Timestamp: time.Now(),
		}

		c.router.RouteEvent(event)
	}

	if err := waitToken(c.client.Subscribe(topic, 0, handler)); err != nil {
		return fmt.Errorf("failed to subscribe to %s: %w", topic, err)
	}

	logger.Info("Subscribed to topic: %s", topic)
	return nil
}

// Publish publishes a message to a topic
func (c *Client) Publish(topic string, payload interface{}) error {
	var data []byte
	var err error

	switch v := payload.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		data, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("failed to marshal payload: %w", err)
		}
	}

	if err := waitToken(c.client.Publish(topic, 0, false, data)); err != nil {
		return fmt.Errorf("failed to publish: %w", err)
	}

	return nil
}

// handleFrigateSnapshot processes JPEG snapshot from Frigate
func (c *Client) handleFrigateSnapshot(dev *types.Device, topic string, payload []byte) {
	// Parse topic: frigate/CameraName/ObjectType/snapshot
	parts := strings.Split(topic, "/")
	if len(parts) < 4 || parts[3] != "snapshot" {
		logger.Debug("Skipping non-snapshot Frigate binary topic: %s", topic)
		return
	}

	objectType := parts[2] // person, car, dog, etc

	logger.Debug("Received %s snapshot from %s (size: %d bytes)", objectType, dev.ID, len(payload))

	// Route event only if router is available
	if c.router == nil {
		return
	}

	// Create event for snapshot
	event := &types.Event{
		Source:    "device",
		Type:      "snapshot",
		Device:    dev.ID,
		Attribute: objectType, // "person", "car", etc
		Topic:     topic,
		Data: map[string]interface{}{
			"object_type": objectType,
			"snapshot":    payload, // Raw JPEG bytes
			"size":        len(payload),
		},
		Timestamp: time.Now(),
	}

	c.router.RouteEvent(event)
}

// Disconnect closes the MQTT connection.
// Note: homeassistant/status belongs to Home Assistant itself (its birth/LWT
// topic); this client must not publish "offline" there.
func (c *Client) Disconnect() {
	c.client.Disconnect(250)
	logger.Debug("MQTT disconnected")
}

// GetInternalClient returns the underlying MQTT client
func (c *Client) GetInternalClient() mqtt.Client {
	return c.client
}

// ParseTopicToPath converts MQTT topic to filesystem path
func ParseTopicToPath(topic string) string {
	return strings.ReplaceAll(topic, "/", "_")
}
