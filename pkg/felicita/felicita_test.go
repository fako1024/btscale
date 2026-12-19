package felicita

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/fako1024/btscale/pkg/scale"
	"github.com/fako1024/gatt"
	"github.com/stretchr/testify/require"
)

func frame(t *testing.T) []byte {
	t.Helper()

	b, err := hex.DecodeString("01022b303030303030206743e34f55890d0a")
	require.NoError(t, err)

	return b
}

func TestTransportSelection(t *testing.T) {
	called := 0
	failure := errors.New("no adapter")
	open := func(...gatt.Option) (gatt.Device, error) {
		called++
		return nil, failure
	}

	_, err := newScale(open)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, called)

	cfg := MQTTConfig{BrokerURL: "tcp://127.0.0.1:1"}
	opt := WithMQTT(cfg)
	cfg.BrokerURL = ""

	for _, conflict := range []func(*Felicita){opt, WithDevice(nil), WithDeviceID("01"), WithDeviceName("FELICITA")} {
		_, err = newScale(open, conflict, opt)
		require.Error(t, err)

		_, err = newScale(open, opt, conflict)
		require.Error(t, err)
	}

	f, err := newScale(open, opt)
	require.NoError(t, err)
	require.Equal(t, "ble/felicita", f.remote.cfg.TopicPrefix)
	require.Equal(t, 5*time.Second, f.remote.cfg.WriteTimeout)
	require.NotEmpty(t, f.remote.cfg.ClientID)
	require.NoError(t, f.Close())
	require.NoError(t, f.Close())
	require.Equal(t, 1, called)

	b, err := configure(MQTTConfig{BrokerURL: "ssl://broker:8883"})
	require.NoError(t, err)
	require.NotEqual(t, b.cfg.ClientID, f.remote.cfg.ClientID)
	require.Equal(t, "broker", b.tls.ServerName)
	require.False(t, b.tls.InsecureSkipVerify)
}

func TestInvalidConfig(t *testing.T) {
	const url = "tcp://localhost:1883"

	for name, cfg := range map[string]MQTTConfig{
		"missing":        {},
		"scheme":         {BrokerURL: "mqtt://broker:1883"},
		"credentials":    {BrokerURL: "tcp://user:secret@broker:1883"},
		"parse":          {BrokerURL: "tcp://%secret:1883"},
		"query":          {BrokerURL: url + "?secret"},
		"port":           {BrokerURL: "tcp://broker:65536"},
		"path":           {BrokerURL: url + "/secret"},
		"timeout":        {BrokerURL: url, WriteTimeout: -1},
		"CA without TLS": {BrokerURL: url, CAFile: "secret"},
		"missing CA":     {BrokerURL: "ssl://broker:8883", CAFile: "secret"},
		"leading":        {BrokerURL: url, TopicPrefix: "/a"},
		"empty":          {BrokerURL: url, TopicPrefix: "a//b"},
		"trailing":       {BrokerURL: url, TopicPrefix: "a/"},
		"plus":           {BrokerURL: url, TopicPrefix: "a/+"},
		"hash":           {BrokerURL: url, TopicPrefix: "a/#"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.Username, cfg.Password = "user", "secret"

			_, err := New(WithMQTT(cfg))
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestDecode(t *testing.T) {
	for _, tc := range []struct {
		weight string
		unit   scale.Unit
		want   float64
		flag   byte
	}{
		{"+000000", scale.UnitGrams, 0, 85},
		{"-001234", scale.UnitOz, -12.34, 34},
		{"+001234", scale.UnitGrams, 12.34, 85},
	} {
		t.Run(tc.weight, func(t *testing.T) {
			b := frame(t)
			copy(b[2:], tc.weight)

			if tc.unit == scale.UnitOz {
				copy(b[9:], "oz")
			}

			b[14] = tc.flag
			local := &Felicita{dataChan: make(chan scale.DataPoint, 1)}
			local.receiveData(nil, b, nil)

			point := await(t, local.dataChan)
			remote := &mqttTransport{
				Felicita: &Felicita{}, broker: &broker{cfg: MQTTConfig{TopicPrefix: "mock"}},
				deliveries: make(chan delivery, 32),
			}
			remote.receive(message{point.TimeStamp, "mock/notify", b})
			require.Equal(t, scale.StateConnected, await(t, remote.deliveries).status.State)
			require.Equal(t, point, await(t, remote.deliveries).point)
			require.Equal(t, local.BatteryLevelRaw(), remote.BatteryLevelRaw())
			require.Equal(t, local.IsBuzzingOnTouch(), remote.IsBuzzingOnTouch())
			require.Equal(t, tc.want, point.Weight)
			require.Equal(t, tc.unit, point.Unit)
			require.Equal(t, 137, local.BatteryLevelRaw())
			require.Equal(t, 0.28, local.BatteryLevel())
			require.Equal(t, tc.flag == 34, local.IsBuzzingOnTouch())
		})
	}

	b := frame(t)
	b[3] = 'x'

	for _, bad := range [][]byte{nil, b, frame(t)[:17], append(frame(t), 0)} {
		_, ok := decode(bad, time.Now())
		require.False(t, ok)

		f := &Felicita{}
		f.receiveData(nil, bad, nil)
		require.Zero(t, f.BatteryLevelRaw())

		remote := &mqttTransport{Felicita: f, broker: &broker{}}
		remote.receive(message{time.Now(), "/notify", bad})
		require.Equal(t, scale.StateScanning, f.ConnectionStatus().State)
	}
}
