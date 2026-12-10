package hubmqtt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Config holds the broker and account settings (the Kerberos Agent's
// AGENT_MQTT_*, AGENT_HUB_KEY, AGENT_HUB_PRIVATE_KEY, AGENT_HUB_ENCRYPTION).
type Config struct {
	Brokers       string // one URI, or several separated by commas (failover)
	Username      string
	Password      string
	HubKey        string
	HubPrivateKey string
	Hide          bool  // hide outgoing payloads with the Hub private key
	Keys          *Keys // end-to-end encryption keys, if the account uses them
	ClientID      string
}

// Handler receives a request for one of the agent's devices.
type Handler func(deviceID string, p Payload)

// Client is a connection to the Hub MQTT broker.
type Client struct {
	cfg    Config
	log    *slog.Logger
	client mqtt.Client

	mu      sync.RWMutex
	handler Handler
}

var brokerScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// ParseBrokers splits a broker list ("tcp://a:1883,ssl://b:8883" or
// "failover:(...)").
func ParseBrokers(raw string) []string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 9 && strings.EqualFold(raw[:9], "failover:") {
		raw = strings.TrimSpace(raw[9:])
		raw = strings.TrimSuffix(strings.TrimPrefix(raw, "("), ")")
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if len(out) > 0 && !brokerScheme.MatchString(part) {
			out[len(out)-1] += "," + part
			continue
		}
		out = append(out, part)
	}
	return out
}

// Connect opens the connection and subscribes to the account's agent topic;
// it keeps reconnecting in the background.
func Connect(ctx context.Context, cfg Config, handler Handler, log *slog.Logger) (*Client, error) {
	brokers := ParseBrokers(cfg.Brokers)
	if len(brokers) == 0 || cfg.HubKey == "" {
		return nil, errors.New("MQTT needs AGENT_MQTT_URI and AGENT_HUB_KEY")
	}
	c := &Client{cfg: cfg, log: log, handler: handler}
	opts := mqtt.NewClientOptions()
	for _, b := range brokers {
		opts.AddBroker(b)
	}
	if cfg.Username != "" || cfg.Password != "" {
		opts.SetUsername(cfg.Username)
		opts.SetPassword(cfg.Password)
	}
	id := cfg.ClientID
	if id == "" {
		id = "doorbell"
	}
	opts.SetClientID(fmt.Sprintf("%s%d", id, rand.IntN(100)))
	opts.SetCleanSession(true)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(5 * time.Second)
	opts.SetMaxReconnectInterval(time.Minute)
	opts.SetKeepAlive(30 * time.Second)
	opts.SetPingTimeout(10 * time.Second)
	opts.SetWriteTimeout(10 * time.Second)
	opts.SetOrderMatters(false)
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.Warn("MQTT connection lost", "error", err)
	})
	opts.SetOnConnectHandler(func(cl mqtt.Client) {
		topic := "kerberos/agent/" + cfg.HubKey
		token := cl.Subscribe(topic, 1, func(_ mqtt.Client, msg mqtt.Message) { c.receive(msg.Payload()) })
		if token.WaitTimeout(10*time.Second) && token.Error() == nil {
			log.Info("MQTT connected, listening for live view requests", "brokers", len(brokers))
		} else {
			log.Warn("MQTT subscribe failed", "error", token.Error())
		}
	})
	c.client = mqtt.NewClient(opts)
	token := c.client.Connect()
	go func() {
		select {
		case <-token.Done():
			if err := token.Error(); err != nil {
				log.Warn("MQTT connect failed, retrying", "error", err)
			}
		case <-ctx.Done():
		}
	}()
	return c, nil
}

func (c *Client) receive(raw []byte) {
	m, err := Decode(raw, c.cfg.HubPrivateKey, c.cfg.Keys)
	if err != nil {
		c.log.Debug("ignoring MQTT message", "error", err)
		return
	}
	if m.Mid == "" || m.Timestamp == 0 || m.DeviceID == "" {
		return
	}
	c.mu.RLock()
	h := c.handler
	c.mu.RUnlock()
	if h != nil {
		h(m.DeviceID, m.Payload)
	}
}

// Publish sends an action for a device to Hub.
func (c *Client) Publish(deviceID, action string, value map[string]any) error {
	b, err := Encode(deviceID, action, value, c.cfg.HubPrivateKey, c.cfg.Hide, c.cfg.Keys, time.Now())
	if err != nil {
		return err
	}
	token := c.client.Publish("kerberos/hub/"+c.cfg.HubKey, 2, false, b)
	if !token.WaitTimeout(5 * time.Second) {
		return errors.New("MQTT publish timed out")
	}
	return token.Error()
}

// Close disconnects.
func (c *Client) Close() {
	if c.client != nil {
		c.client.Disconnect(250)
	}
}
