package felicita

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/fako1024/btscale/pkg/scale"
)

const silenceLimit = 10 * time.Second

type delivery struct {
	status *scale.ConnectionStatus
	point  scale.DataPoint
}

// Felicita.mu guards last, link and pending. Only the supervisor consumes
// the current session's inbox; old callbacks cannot reach a new stream.
type mqttTransport struct {
	last time.Time
	*Felicita
	*broker
	cancel     context.CancelFunc
	deliveries chan delivery
	force      chan struct{}
	requests   chan *request
	link       chan struct{}
	pending    *request
	workers    sync.WaitGroup
}

func (f *Felicita) startMQTT(cfg MQTTConfig) error {
	b, err := configure(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &mqttTransport{
		Felicita: f, broker: b, cancel: cancel,
		deliveries: make(chan delivery, 512),
		force:      make(chan struct{}, 1),
		requests:   make(chan *request),
	}
	f.remote = m

	m.workers.Add(3)

	go m.supervise(ctx)
	go m.deliver()
	go m.adjust()

	return nil
}

func (m *mqttTransport) stop() {
	m.mu.Lock()
	m.closed = true
	m.invalidate()
	m.connectionStatus = scale.ConnectionStatus{State: scale.StateDisconnected}
	close(m.doneChan)
	m.mu.Unlock()

	m.cancel()
	m.workers.Wait()
}

func (m *mqttTransport) deliver() {
	defer m.workers.Done()

	for {
		select {
		case <-m.doneChan:
			return
		case d := <-m.deliveries:
			select {
			case <-m.doneChan:
				return
			default:
			}

			if d.status != nil {
				m.deliverStatus(*d.status)
			} else {
				m.deliverData(d.point)
			}
		}
	}
}

func (m *mqttTransport) adjust() {
	defer m.workers.Done()

	var previous <-chan struct{}

	for {
		select {
		case <-m.doneChan:
			return
		case <-m.force:
			m.mu.Lock()
			link := m.link
			m.mu.Unlock()

			if link != nil && link != previous {
				previous = link
				m.forceBuzzerSetting(link)
			}
		}
	}
}

// enqueue never waits on the consumer. Reserve room for state transitions
// during a long database stall and report each dropped event.
func (m *mqttTransport) enqueue(d delivery) {
	if d.status != nil || len(m.deliveries) < cap(m.deliveries)-16 {
		select {
		case m.deliveries <- d:
			return
		default:
		}
	}

	m.logger.Warn("MQTT delivery queue full; dropped scale event")
}

// invalidate requires mu. Closing link interrupts both writes and flag waits.
func (m *mqttTransport) invalidate() {
	if m.link != nil {
		close(m.link)
		m.link = nil
		m.pending = nil
		m.hasReceivedData = false
	}
}

func (m *mqttTransport) disconnectStream(err error) {
	m.mu.Lock()

	if m.link == nil {
		m.mu.Unlock()
		return
	}

	m.invalidate()

	status := scale.ConnectionStatus{State: scale.StateDisconnected, Error: err}
	m.connectionStatus = status
	m.mu.Unlock()

	m.enqueue(delivery{status: &status})
}

func (m *mqttTransport) accept(s sample) {
	m.mu.Lock()

	if m.closed {
		m.mu.Unlock()
		return
	}

	m.last = s.point.TimeStamp

	first := m.apply(s)
	if first {
		m.link = make(chan struct{})
		m.connectionStatus = scale.ConnectionStatus{State: scale.StateConnected}
	}

	m.mu.Unlock()

	if first {
		select {
		case m.force <- struct{}{}:
		default:
		}

		m.enqueue(delivery{status: &scale.ConnectionStatus{State: scale.StateConnected}})
	}

	m.enqueue(delivery{point: s.point})
}

type publisher interface {
	Publish(string, byte, bool, interface{}) mqtt.Token
}

func (m *mqttTransport) stream(ctx context.Context, inbox <-chan message, client publisher) {
	// Publish can block even before Paho returns a token. Keep processing
	// notifications and results independently of that network handoff.
	finished := make(chan struct{})
	go func() {
		defer close(finished)

		for {
			select {
			case <-ctx.Done():
				return
			case r := <-m.requests:
				m.mu.Lock()
				current := m.pending == r
				m.mu.Unlock()

				if current && ctx.Err() == nil && time.Now().Before(r.deadline) {
					r.published <- client.Publish(m.cfg.TopicPrefix+"/write/"+r.id, 0, false, []byte{r.cmd})
				}
			}
		}
	}()

	defer func() {
		m.disconnectStream(errOffline)
		<-finished
	}()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			m.checkSilence(now)
		case msg := <-inbox:
			m.receive(msg)
		}
	}
}

func (m *mqttTransport) checkSilence(now time.Time) {
	m.mu.Lock()
	expired := m.link != nil && now.Sub(m.last) >= silenceLimit
	m.mu.Unlock()

	if expired {
		m.disconnectStream(errors.New("no fresh scale notifications for 10 seconds"))
	}
}

func (m *mqttTransport) receive(msg message) {
	p := m.cfg.TopicPrefix
	switch msg.topic {
	case p + "/connected":
		if string(msg.payload) == "false" {
			m.disconnectStream(nil)
		}
	case p + "/notify":
		if s, ok := decode(msg.payload, msg.at); ok {
			m.accept(s)
		}
	default:
		id, ok := strings.CutPrefix(msg.topic, p+"/write_result/")
		if !ok {
			return
		}

		m.mu.Lock()
		defer m.mu.Unlock()

		if r := m.pending; r != nil && r.id == id && msg.at.Before(r.deadline) {
			r.result <- string(msg.payload)

			m.pending = nil
		}
	}
}

// Logical commands are serialized, so there is at most one pending byte.
type request struct {
	deadline  time.Time
	published chan mqtt.Token
	result    chan string
	id        string
	cmd       byte
}

func (m *mqttTransport) write(link <-chan struct{}, cmd byte) error {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("generate MQTT command ID: %w", err)
	}

	now := time.Now()
	r := &request{
		id: fmt.Sprintf("%013d-%x", now.UnixMilli(), nonce), cmd: cmd,
		deadline:  now.Add(m.cfg.WriteTimeout),
		published: make(chan mqtt.Token, 1), result: make(chan string, 1),
	}

	m.mu.Lock()

	if link == nil || link != m.link {
		m.mu.Unlock()
		return errOffline
	}

	m.pending = r
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.pending == r {
			m.pending = nil
		}
		m.mu.Unlock()
	}()

	timer := time.NewTimer(time.Until(r.deadline))
	defer timer.Stop()

	select {
	case <-link:
		return errOffline
	case <-timer.C:
		return errors.New("MQTT deadline before publish")
	case m.requests <- r:
		m.logger.Debugf("MQTT write requested: byte=0x%02x id=%s", cmd, r.id)
	}

	var (
		token mqtt.Token
		done  <-chan struct{}
	)

	for {
		select {
		case <-link:
			return fmt.Errorf("MQTT command outcome unknown: %w", errOffline)
		case <-timer.C:
			if token == nil || done != nil {
				return fmt.Errorf("MQTT write timed out during publish (id=%s); outcome unknown", r.id)
			}

			return fmt.Errorf("MQTT write timed out waiting for bridge reply (id=%s); outcome unknown", r.id)
		case token = <-r.published:
			done = token.Done()
		case <-done:
			if token.Error() != nil {
				return errors.New("MQTT publish failed; outcome unknown")
			}

			m.logger.Debugf("MQTT publish complete: id=%s, awaiting bridge reply", r.id)

			done = nil
		case result := <-r.result:
			switch result {
			case "ok":
				m.logger.Debugf("MQTT bridge reply: id=%s ok after %v", r.id, time.Since(now).Round(time.Millisecond))

				return nil
			case "invalid", "expired", "offline", "busy":
				return fmt.Errorf("bridge rejected command: %s", result)
			case "timeout", "error":
				return fmt.Errorf("bridge %s; outcome unknown", result)
			default:
				return errors.New("unexpected bridge reply; outcome unknown")
			}
		}
	}
}
