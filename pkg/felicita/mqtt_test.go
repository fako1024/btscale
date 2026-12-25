package felicita

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/stretchr/testify/require"
)

// A single-client loopback broker doubles as the HA bridge. All commands
// terminate here, regardless of the developer's MQTT or Bluetooth setup.
type mockBridge struct {
	*testing.T
	*Felicita
	ln     *net.TCPListener
	conn   net.Conn
	data   chan scale.DataPoint
	states chan scale.ConnectionStatus
}

func setup(t *testing.T, timeout time.Duration, opts ...func(*Felicita)) *mockBridge {
	t.Helper()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	cfg := MQTTConfig{BrokerURL: "tcp://" + ln.Addr().String(), TopicPrefix: "mock", WriteTimeout: timeout}

	f, err := New(append(opts, WithMQTT(cfg))...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })

	b := &mockBridge{T: t, Felicita: f, ln: ln, data: make(chan scale.DataPoint, 32), states: make(chan scale.ConnectionStatus, 16)}
	f.SetDataChannel(b.data)
	f.SetStateChangeChannel(b.states)

	return b
}

func (b *mockBridge) readPacket() packets.ControlPacket {
	b.Helper()
	require.NoError(b.T, b.conn.SetReadDeadline(time.Now().Add(3*time.Second)))

	p, err := packets.ReadPacket(b.conn)
	require.NoError(b.T, err)

	return p
}

func (b *mockBridge) acceptClient() {
	b.Helper()
	require.NoError(b.T, b.ln.SetDeadline(time.Now().Add(3*time.Second)))

	conn, err := b.ln.Accept()
	require.NoError(b.T, err)
	b.Cleanup(func() { _ = conn.Close() })

	b.conn = conn

	p := b.readPacket().(*packets.ConnectPacket)
	require.True(b.T, p.CleanSession)
	require.Equal(b.T, byte(4), p.ProtocolVersion)
	require.NotEmpty(b.T, p.ClientIdentifier)
}

func (b *mockBridge) subscribe() {
	b.Helper()
	b.acceptClient()
	require.NoError(b.T, packets.NewControlPacket(packets.Connack).Write(b.conn))

	sub := b.readPacket().(*packets.SubscribePacket)
	require.ElementsMatch(b.T, []string{"mock/connected", "mock/notify", "mock/write_result/+"}, sub.Topics)
	require.Equal(b.T, []byte{0, 0, 0}, sub.Qoss)

	ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	ack.MessageID = sub.MessageID
	ack.ReturnCodes = sub.Qoss
	require.NoError(b.T, ack.Write(b.conn))
}

func (b *mockBridge) publish(topic string, payload []byte, retained bool) {
	b.Helper()

	p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	p.TopicName, p.Payload, p.Retain = "mock/"+topic, payload, retained
	require.NoError(b.T, p.Write(b.conn))
}

func (b *mockBridge) commandByte(want byte) string {
	b.Helper()

	p := b.readPacket().(*packets.PublishPacket)
	require.False(b.T, p.Retain)
	require.Zero(b.T, p.Qos)
	require.Equal(b.T, []byte{want}, p.Payload)
	require.Regexp(b.T, `^mock/write/[0-9]{13}-[0-9a-f]{16}$`, p.TopicName)

	return "write_result/" + strings.TrimPrefix(p.TopicName, "mock/write/")
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v, ok := <-ch:
		require.True(t, ok)
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scale event")
	}

	var zero T

	return zero
}

func async(fn func() error) <-chan error {
	result := make(chan error, 1)
	go func() { result <- fn() }()

	return result
}

func TestLocalBrokerSmoke(t *testing.T) {
	b := setup(t, 0)
	b.subscribe()
	b.publish("connected", []byte("true"), true)
	b.publish("notify", frame(t), true)
	b.publish("notify", []byte("short"), false)
	require.Equal(t, scale.StateScanning, b.ConnectionStatus().State)
	require.ErrorIs(t, b.Tare(), errOffline)

	b.publish("connected", []byte("false"), false)

	raw := frame(t)
	copy(raw[2:], "-000123")

	start := time.Now()

	b.publish("notify", raw, false)
	b.publish("notify", raw, false)
	b.publish("connected", []byte("true"), false)
	b.publish("connected", []byte("true"), false)
	b.publish("notify", frame(t), false)
	require.Equal(t, scale.StateConnected, await(t, b.states).State)

	for _, w := range []float64{-1.23, -1.23, 0} {
		point := await(t, b.data)
		require.Equal(t, w, point.Weight)
		require.Equal(t, scale.Unit(scale.UnitGrams), point.Unit)
		require.False(t, point.TimeStamp.Before(start))
		start = point.TimeStamp
	}

	require.Equal(t, 137, b.BatteryLevelRaw())
	require.False(t, b.IsBuzzingOnTouch())

	result := async(b.Tare)
	old := b.commandByte('T')
	b.publish("connected", []byte("false"), false)
	require.ErrorIs(t, await(t, result), errOffline)
	require.Equal(t, scale.StateDisconnected, await(t, b.states).State)
	b.publish("connected", []byte("false"), false)
	b.publish("notify", raw, false)
	require.Equal(t, scale.StateConnected, await(t, b.states).State)
	require.Equal(t, -1.23, await(t, b.data).Weight)

	result = async(b.Tare)
	b.commandByte('T')
	require.NoError(t, b.conn.Close())
	require.ErrorIs(t, await(t, result), errOffline)
	require.Equal(t, scale.StateDisconnected, await(t, b.states).State)
	b.subscribe()
	b.publish("notify", raw, false)
	require.Equal(t, scale.StateConnected, await(t, b.states).State)

	result = async(b.TogglePrecision)
	reply := b.commandByte('D')
	b.publish(old, []byte("invalid"), false)
	b.publish(reply, []byte("ok"), false)
	require.NoError(t, await(t, result))
}

func TestCommands(t *testing.T) {
	b := setup(t, 0)
	b.subscribe()
	b.publish("notify", frame(t), false)
	await(t, b.data)

	for _, tc := range []struct {
		fn  func() error
		cmd byte
	}{
		{b.Tare, 'T'}, {b.StartTimer, 'R'}, {b.StopTimer, 'S'}, {b.ResetTimer, 'C'},
		{b.TogglePrecision, 'D'}, {b.ToggleBuzzingOnTouch, 'B'},
		{func() error { return b.SetUnit(scale.UnitOz) }, 'U'},
	} {
		result := async(tc.fn)
		topic := b.commandByte(tc.cmd)
		b.publish(topic+"x", []byte("invalid"), false)
		b.publish(topic, []byte("busy"), true)
		b.publish(topic, []byte("ok"), false)
		require.NoError(t, await(t, result))
	}

	require.Zero(t, b.ElapsedTime())
	require.NoError(t, b.SetUnit(scale.UnitGrams))

	for _, token := range []string{"invalid", "expired", "offline", "busy", "timeout", "error", "unexpected"} {
		result := async(b.Tare)
		topic := b.commandByte('T')
		b.publish(topic, []byte(token), false)
		require.ErrorContains(t, await(t, result), token)
	}
}

func TestTimeoutAndLateReply(t *testing.T) {
	b := setup(t, 250*time.Millisecond)
	b.subscribe()
	b.publish("notify", frame(t), false)
	await(t, b.data)

	result := async(b.TogglePrecision)
	old := b.commandByte('D')

	require.ErrorContains(t, await(t, result), "outcome unknown")

	result = async(b.Tare)
	current := b.commandByte('T')
	b.publish(old, []byte("ok"), false)
	b.publish(current, []byte("busy"), false)
	require.ErrorContains(t, await(t, result), "busy")
}

func TestBlockedScannerBuzz(t *testing.T) {
	b := setup(t, 0)
	b.subscribe()

	blocked := make(chan scale.DataPoint)
	b.SetDataChannel(blocked)
	b.publish("notify", frame(t), false)
	await(t, blocked)

	for _, n := range []int{1, 2} {
		if n == 2 {
			// Start the second sequence with touch enabled. The ACK on
			// the next command is an ordered barrier for the flag update.
			raw := frame(t)
			raw[14] = 34
			b.publish("notify", raw, false)

			barrier := async(b.Tare)
			b.publish(b.commandByte('T'), []byte("ok"), false)
			require.NoError(t, await(t, barrier))
		}

		result := async(func() error { return b.Buzz(n) })

		for i := 0; i < 2*n; i++ {
			reply := b.commandByte('B')
			b.publish(reply, []byte("ok"), false)

			// A stale flag after ACK must not complete the transition.
			raw := frame(t)
			if (i%2 == 1) != (n == 2) {
				raw[14] = 34
			}

			b.publish("notify", raw, false)
			raw[14] ^= 34 ^ 85
			b.publish("notify", raw, false)
		}

		require.NoError(t, await(t, result))
		require.Equal(t, n == 2, b.IsBuzzingOnTouch())
	}

	result := async(b.Tare)
	b.commandByte('T')
	require.NoError(t, await(t, async(b.Close)))
	require.ErrorIs(t, await(t, result), errOffline)
	require.NoError(t, b.Close())
}

func TestInitialBuzzer(t *testing.T) {
	b := setup(t, 0, WithForceBuzzerSettingOnConnect(BuzzerSettingOn))
	b.subscribe()

	for i := 0; i < 2; i++ {
		b.publish("notify", frame(t), false)
		topic := b.commandByte('B')
		b.publish("notify", frame(t), false)
		b.publish(topic, []byte("ok"), false)

		raw := frame(t)
		raw[14] = 34
		b.publish("notify", raw, false)
		require.Equal(t, scale.StateConnected, await(t, b.states).State)

		result := async(b.Tare)
		topic = b.commandByte('T')
		b.publish(topic, []byte("ok"), false)
		require.NoError(t, await(t, result))
		b.publish("notify", frame(t), false)
		b.publish("connected", []byte("false"), false)
		require.Equal(t, scale.StateDisconnected, await(t, b.states).State)
	}
}

func TestCloseDuringHandshake(t *testing.T) {
	b := setup(t, 0)
	b.acceptClient()
	require.NoError(t, await(t, async(b.Close)))
}

func TestSubscriptionRejected(t *testing.T) {
	b := setup(t, 0)
	b.acceptClient()
	require.NoError(t, packets.NewControlPacket(packets.Connack).Write(b.conn))

	sub := b.readPacket().(*packets.SubscribePacket)
	b.publish("notify", frame(t), false)

	ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	ack.MessageID, ack.ReturnCodes = sub.MessageID, []byte{0, 0, 128}
	require.NoError(t, ack.Write(b.conn))
	b.subscribe()
	require.Equal(t, scale.StateScanning, b.ConnectionStatus().State)
	require.Empty(t, b.data)
	b.publish("notify", frame(t), false)
	await(t, b.data)
}

func TestHandlerCanBuzz(t *testing.T) {
	b := setup(t, 0)
	b.subscribe()

	done := make(chan error, 1)

	b.SetStateChangeHandler(func(s scale.ConnectionStatus) {
		if s.State == scale.StateConnected {
			done <- b.Buzz(1)
		}
	})

	points := make(chan scale.DataPoint, 3)

	b.SetDataHandler(func(d scale.DataPoint) { points <- d })
	b.publish("notify", frame(t), false)

	for _, flag := range []byte{34, 85} {
		reply := b.commandByte('B')
		raw := frame(t)
		raw[14] = flag
		b.publish("notify", raw, false)
		b.publish(reply, []byte("ok"), false)
	}

	require.NoError(t, await(t, done))

	for i := 0; i < 3; i++ {
		require.Equal(t, await(t, points), await(t, b.data))
	}
}

type stalledPublisher struct {
	topic   chan string
	release chan struct{}
}

func (p stalledPublisher) Publish(topic string, _ byte, _ bool, _ interface{}) mqtt.Token {
	p.topic <- topic

	<-p.release

	return &mqtt.PublishToken{}
}

func TestEarlyReplyAndSilence(t *testing.T) {
	f := &Felicita{commands: make(chan struct{}, 1), logger: &scale.NullLogger{}}
	m := &mqttTransport{
		Felicita: f, broker: &broker{cfg: MQTTConfig{TopicPrefix: "p", WriteTimeout: time.Second}},
		deliveries: make(chan delivery, 32), requests: make(chan *request),
	}
	f.remote = m
	p := stalledPublisher{make(chan string), make(chan struct{})}
	inbox := make(chan message, 2)

	ctx, cancel := context.WithCancel(context.Background())
	finished := async(func() error {
		m.stream(ctx, inbox, p)
		return nil
	})

	defer func() {
		cancel()
		close(p.release)
		require.NoError(t, await(t, finished))
	}()

	now := time.Now()
	inbox <- message{now, "p/notify", frame(t)}

	await(t, m.deliveries)
	require.Equal(t, now, await(t, m.deliveries).point.TimeStamp)

	result := async(f.Tare)

	topic := await(t, p.topic)
	inbox <- message{time.Now(), strings.Replace(topic, "/write/", "/write_result/", 1), []byte("ok")}

	require.NoError(t, await(t, result))
	m.checkSilence(now.Add(silenceLimit))
	require.Equal(t, scale.StateDisconnected, f.ConnectionStatus().State)
	require.ErrorIs(t, f.Tare(), errOffline)
}
