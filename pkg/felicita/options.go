package felicita

import (
	"time"

	"github.com/fako1024/btscale/pkg/scale"
	"github.com/fako1024/gatt"
)

// MQTTConfig selects a Felicita MQTT 0.2.0 bridge.
type MQTTConfig struct {
	BrokerURL    string // tcp://host:1883 or ssl://host:8883
	TopicPrefix  string // defaults to ble/felicita
	ClientID     string // generated when empty
	Username     string
	Password     string
	CAFile       string        // optional extra PEM trust roots for ssl
	WriteTimeout time.Duration // zero selects five seconds
}

// WithMQTT replaces local GATT. The bridge selects the Bluetooth device.
func WithMQTT(cfg MQTTConfig) func(*Felicita) {
	return func(f *Felicita) {
		f.mqttConfig = &cfg
		f.mqttSelections++
	}
}

// BuzzerSetting denotes the basic Buzzer (on touch) setting of the scale
type BuzzerSetting string

const (

	// BuzzerSettingOn denotes that the basic Buzzer (on touch) setting is on
	BuzzerSettingOn = "ON"

	// BuzzerSettingOff denotes that the basic Buzzer (on touch) setting is off
	BuzzerSettingOff = "OFF"
)

// WithDeviceID sets the local Bluetooth device ID. Incompatible with WithMQTT.
func WithDeviceID(deviceID string) func(*Felicita) {
	return func(f *Felicita) {
		f.deviceID = deviceID
		f.localOption = true
	}
}

// WithDeviceName sets the local Bluetooth device name. Incompatible with WithMQTT.
func WithDeviceName(deviceName string) func(*Felicita) {
	return func(f *Felicita) {
		f.deviceName = deviceName
		f.localOption = true
	}
}

// WithDevice sets the Bluetooth device
func WithDevice(btDevice gatt.Device) func(*Felicita) {
	return func(f *Felicita) {
		f.btDevice = btDevice
		f.localOption = true
	}
}

// WithLogger sets a logger
func WithLogger(logger scale.Logger) func(*Felicita) {
	return func(f *Felicita) {
		f.logger = logger
	}
}

// WithForceBuzzerSettingOnConnect ensures that the basic Buzzer (on touch) setting
// is correct upon connection
func WithForceBuzzerSettingOnConnect(setting BuzzerSetting) func(*Felicita) {
	return func(f *Felicita) {
		f.forceBuzzerSettingOnConnect = setting
	}
}
