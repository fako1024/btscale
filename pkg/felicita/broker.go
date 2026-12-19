package felicita

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const networkTimeout = 5 * time.Second

type broker struct {
	tls     *tls.Config
	address string
	cfg     MQTTConfig
}

func configure(cfg MQTTConfig) (*broker, error) {
	u, err := url.Parse(cfg.BrokerURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" ||
		strings.ContainsAny(cfg.BrokerURL, "?#") || (u.Scheme != "tcp" && u.Scheme != "ssl") {
		return nil, errors.New("expected tcp://host:port or ssl://host:port without credentials")
	}

	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return nil, errors.New("invalid MQTT broker port")
	}

	if cfg.TopicPrefix == "" {
		cfg.TopicPrefix = "ble/felicita"
	}

	p := cfg.TopicPrefix
	if strings.ContainsAny(p, "#+\x00") || strings.Contains(p, "//") ||
		strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") ||
		!utf8.ValidString(p) || len(p)+len("/write_result/")+30 > 65535 {
		return nil, errors.New("invalid MQTT topic prefix")
	}

	if cfg.WriteTimeout < 0 {
		return nil, errors.New("negative MQTT write timeout")
	}

	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 5 * time.Second
	}

	if cfg.ClientID == "" {
		var id [11]byte
		if _, err := rand.Read(id[:]); err != nil {
			return nil, fmt.Errorf("generate MQTT client ID: %w", err)
		}

		cfg.ClientID = fmt.Sprintf("f%x", id)
	}

	for _, field := range []string{cfg.ClientID, cfg.Username} {
		if len(field) > 65535 || !utf8.ValidString(field) || strings.ContainsRune(field, 0) {
			return nil, errors.New("invalid MQTT client ID or username")
		}
	}

	if len(cfg.Password) > 65535 || (cfg.Password != "" && cfg.Username == "") {
		return nil, errors.New("MQTT password requires username and at most 65535 bytes")
	}

	b := &broker{cfg: cfg, address: u.Host}
	if u.Scheme == "ssl" {
		b.tls = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	}

	if cfg.CAFile != "" {
		if b.tls == nil {
			return nil, errors.New("MQTT CA file requires ssl")
		}

		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, errors.New("cannot read MQTT CA file")
		}

		roots, err := x509.SystemCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("cannot load MQTT trust roots")
		}

		b.tls.RootCAs = roots
	}

	return b, nil
}

// Each attempt has its own client and inbox. Only the supervisor reconnects:
// Paho must never queue a toggle for a later connection.
func (m *mqttTransport) supervise(ctx context.Context) {
	defer m.workers.Done()

	delay := 250 * time.Millisecond

	for ctx.Err() == nil {
		if m.connect(ctx) {
			delay = 250 * time.Millisecond
		}

		if ctx.Err() != nil {
			return
		}

		m.logger.Warnf("MQTT session unavailable; reconnecting in %v", delay)

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			if delay < 8*time.Second {
				delay *= 2
			}
		}
	}
}

type message struct {
	at      time.Time
	topic   string
	payload []byte
}

func (m *mqttTransport) connect(ctx context.Context) bool {
	dialer := &net.Dialer{Timeout: networkTimeout}

	var (
		conn net.Conn
		err  error
	)

	if m.tls != nil {
		d := tls.Dialer{NetDialer: dialer, Config: m.tls}
		conn, err = d.DialContext(ctx, "tcp", m.address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", m.address)
	}

	if err != nil {
		return false
	}

	defer func() { _ = conn.Close() }()

	session, cancel := context.WithCancel(ctx)
	defer cancel()

	opts := mqtt.NewClientOptions().AddBroker(m.cfg.BrokerURL).
		SetClientID(m.cfg.ClientID).SetUsername(m.cfg.Username).SetPassword(m.cfg.Password).
		SetProtocolVersion(4).SetCleanSession(true).SetOrderMatters(true).
		SetAutoReconnect(false).SetConnectRetry(false).SetConnectTimeout(networkTimeout).
		SetWriteTimeout(time.Second).SetKeepAlive(15 * time.Second).SetPingTimeout(networkTimeout).
		SetConnectionLostHandler(func(mqtt.Client, error) { cancel() }).
		SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) {
			return conn, nil
		})
	client := mqtt.NewClient(opts)

	token := client.Connect()
	select {
	case <-session.Done():
		_ = conn.Close()

		token.Wait()
	case <-token.Done():
	}

	if token.Error() != nil {
		return false
	}

	defer client.Disconnect(100)

	inbox := make(chan message, 256)
	p := m.cfg.TopicPrefix
	topics := map[string]byte{p + "/connected": 0, p + "/notify": 0, p + "/write_result/+": 0}
	sub := client.SubscribeMultiple(topics, func(_ mqtt.Client, msg mqtt.Message) {
		at := time.Now()

		if msg.Retained() && msg.Topic() != p+"/connected" {
			return
		}

		payload := msg.Payload()
		if len(payload) > 18 {
			return
		}

		select {
		case inbox <- message{at, msg.Topic(), append([]byte(nil), payload...)}:
		default:
			// A gap can hide feedback or a disconnect. Invalidate the session.
			cancel()
		}
	})

	select {
	case <-session.Done():
		return false
	case <-time.After(networkTimeout):
		return false
	case <-sub.Done():
		if sub.Error() != nil {
			return false
		}

		results := sub.(*mqtt.SubscribeToken).Result()
		for topic := range topics {
			if qos, ok := results[topic]; !ok || qos != 0 {
				m.logger.Warn("MQTT subscription rejected")
				return false
			}
		}
	}

	m.stream(session, inbox, client)

	return true
}
