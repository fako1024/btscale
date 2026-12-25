package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type testScale struct {
	scale.Scale
	buzzes []int
	units  []scale.Unit
	state  scale.State
	tares  int
}

// Drive the real stdin parser and MQTT client against a loopback bridge.
// The final toggle deliberately gets no reply despite ongoing notifications.
func TestConsoleBuzzMQTT(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.NoError(t, ln.SetDeadline(time.Now().Add(3*time.Second)))

	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core).Sugar()
	cfg := felicita.MQTTConfig{BrokerURL: "tcp://" + ln.Addr().String(), WriteTimeout: 500 * time.Millisecond}

	s, err := felicita.New(felicita.WithMQTT(cfg), felicita.WithLogger(logger))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	data := make(chan scale.DataPoint, 10)
	s.SetDataChannel(data)

	conn, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(4*time.Second)))

	read := func() packets.ControlPacket {
		t.Helper()

		p, err := packets.ReadPacket(conn)
		require.NoError(t, err)

		return p
	}
	send := func(topic string, payload []byte) {
		t.Helper()

		p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		p.TopicName, p.Payload = topic, payload
		require.NoError(t, p.Write(conn))
	}

	require.IsType(t, &packets.ConnectPacket{}, read())
	require.NoError(t, packets.NewControlPacket(packets.Connack).Write(conn))

	sub := read().(*packets.SubscribePacket)
	ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	ack.MessageID, ack.ReturnCodes = sub.MessageID, sub.Qoss
	require.NoError(t, ack.Write(conn))

	raw, err := hex.DecodeString("01022b303030303030206743e34f55890d0a")
	require.NoError(t, err)
	send("ble/felicita/notify", raw)

	select {
	case <-data:
	case <-time.After(2 * time.Second):
		t.Fatal("no initial notification")
	}

	input := strings.NewReader("status\nbuzz 1\nbuzz 2\nbuzz 1\nquit\n")
	done := make(chan error, 1)

	go func() { done <- console(t.Context(), s, logger, input) }()

	for i := 0; i < 7; i++ {
		p := read().(*packets.PublishPacket)
		require.Equal(t, []byte{0x42}, p.Payload)
		require.Regexp(t, `^ble/felicita/write/[0-9]{13}-[0-9a-f]{16}$`, p.TopicName)

		if i < 6 {
			send(strings.Replace(p.TopicName, "/write/", "/write_result/", 1), []byte("ok"))

			raw[14] ^= 0x22 ^ 0x55
		}

		send("ble/felicita/notify", raw)
	}

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("console stuck after missing bridge reply")
	}

	require.Equal(t, 1, logs.FilterMessage("buzz 1: ok").Len())
	require.Equal(t, 1, logs.FilterMessage("buzz 2: ok").Len())
	require.Equal(t, 6, logs.FilterMessageSnippet("buzzer feedback:").Len())
	require.Equal(t, 1, logs.FilterMessageSnippet("timed out waiting for bridge reply").Len())
}

func (s *testScale) ConnectionStatus() scale.ConnectionStatus {
	return scale.ConnectionStatus{State: s.state}
}

func (s *testScale) IsBuzzingOnTouch() bool { return false }

func (s *testScale) Tare() error {
	s.tares++

	return errors.New("bridge busy")
}

func (s *testScale) Buzz(n int) error {
	s.buzzes = append(s.buzzes, n)

	return nil
}

func (s *testScale) SetUnit(unit scale.Unit) error {
	s.units = append(s.units, unit)

	return nil
}

func TestConsole(t *testing.T) {
	s := &testScale{}
	require.Error(t, execute(s, "tare"))
	require.Zero(t, s.tares)

	s.state = scale.StateConnected
	input := strings.NewReader("status\nbuzz  1\ntare\nbuzz\t2\nunit oz\nunit g\nquit\ntare\n")
	require.NoError(t, console(context.Background(), s, &scale.NullLogger{}, input))
	require.Equal(t, 1, s.tares, "failed writes must not be retried")
	require.Equal(t, []int{1, 2}, s.buzzes)
	require.Equal(t, []scale.Unit{scale.UnitOz, scale.UnitGrams}, s.units)
}
