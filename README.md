# Go package to facilitate data access and management of Bluetooth-based scales

[![Github Release](https://img.shields.io/github/release/fako1024/btscale.svg)](https://github.com/fako1024/btscale/releases)
[![GoDoc](https://godoc.org/github.com/fako1024/btscale?status.svg)](https://godoc.org/github.com/fako1024/btscale/)
[![Go Report Card](https://goreportcard.com/badge/github.com/fako1024/btscale)](https://goreportcard.com/report/github.com/fako1024/btscale)
[![Build/Test Status](https://github.com/fako1024/btscale/workflows/Go/badge.svg)](https://github.com/fako1024/btscale/actions?query=workflow%3AGo)

This package allows to extract structured data from bluetooth-based remote scales and provides a management interface to control said devices. Usage is fairly trivial (see examples directory for a simple console logger implementation and a tool for controlling basic functions).

## Features
- Local Bluetooth or the Home Assistant Felicita MQTT 0.2.0 bridge
- Control of basic settings (via multiple interfaces)
  - Status
  - Battery level
  - Weight unit
  - Measurement precision
  - Buzzer
- Extraction of scale data (both channel and handler concept supported)  
	- Timestamp
	- Weight / Unit
- Timer functionality
- REST API wrapper (optional) to support remote interaction with scale functions

## Installation
```bash
go get -u github.com/fako1024/btscale
```

## API summary
The following API interfaces / methods are exposed:
```
// Basic denotes a basic coffee scale
type Basic interface {

	// ConnectionStatus returns the current connection status of the scale device
	ConnectionStatus() ConnectionStatus

	// BatteryLevel returns the current battery level
	BatteryLevel() float64

	// BatteryLevelRaw returns the current battery level in its raw form
	BatteryLevelRaw() int

	// Unit returns the current weight unit
	Unit() Unit

	// SetUnit sets the weight unit
	SetUnit(unit Unit) error

	// Tare tares the scale
	Tare() error

	// TogglePrecision toggles the weight precision between 0.1 and 0.01
	TogglePrecision() error

	// SetStateChangeHandler defines a handler function that is called upon state change
	SetStateChangeHandler(fn func(status ConnectionStatus))

	// SetStateChangeChannel defines a handler function that is called upon state change
	SetStateChangeChannel(ch chan ConnectionStatus)

	// SetDataHandler defines a handler function that is called upon retrieval of data
	SetDataHandler(fn func(data DataPoint))

	// SetDataChannel defines a handler function that is called upon retrieval of data
	SetDataChannel(ch chan DataPoint)

	// Close terminates the connection to the device
	Close() error
}

// Buzzer denotes audible signaling functionality
type Buzzer interface {

	// IsBuzzingOnTouch returs if the buzzer  (on user interaction) is on / off
	IsBuzzingOnTouch() bool

	// ToggleBuzzingOnTouch turns the buzzer (on user interaction) on / off
	ToggleBuzzingOnTouch() error

	// Buzz requests the scale to beep / buzz n times
	Buzz(n int) error
}

// Timer denotes timer / stopwatch functionality
type Timer interface {

	// StartTimer starts the timer / stopwatch
	StartTimer() error

	// StopTimer stops the timer / stopwatch
	StopTimer() error

	// ResetTimer resets the timer / stopwatch
	ResetTimer() error

	// ElapsedTime returns the current timer value
	ElapsedTime() time.Duration
}

// WithTimer denotes a scale with timer functionality
type WithTimer interface {
	Basic
	Timer
}

// WithBuzzer denotes a scale with buzzer functionality
type WithBuzzer interface {
	Basic
	Buzzer
}

// Scale denotes the "default" scale containing all functionality
type Scale interface {
	Basic
	Buzzer
	Timer
}
```

## Felicita over MQTT

`felicita.New()` uses local GATT. Pass `felicita.WithMQTT(cfg)` to use the
same `*felicita.Felicita` and `scale.Scale` API on a host without a Bluetooth
adapter, BlueZ, D-Bus or elevated privileges. Home Assistant selects the
device and owns the BLE connection. `New` rejects repeated `WithMQTT` options
and combinations with `WithDevice`, `WithDeviceID` or `WithDeviceName` in
either order. `WithMQTT` takes a copy of the configuration.

```go
package main

import (
    "log"
    "os"
    "time"

    "github.com/fako1024/btscale/pkg/felicita"
    "github.com/fako1024/btscale/pkg/scale"
)

func main() {
    cfg := felicita.MQTTConfig{
        BrokerURL:    "ssl://mqtt.example.org:8883",
        TopicPrefix:  "ble/felicita",
        ClientID:     "", // generate a unique ID
        Username:     os.Getenv("MQTT_USERNAME"),
        Password:     os.Getenv("MQTT_PASSWORD"),
        CAFile:       os.Getenv("MQTT_CA_FILE"),
        WriteTimeout: 5 * time.Second,
    }
    f, err := felicita.New(felicita.WithMQTT(cfg),
        felicita.WithLogger(scale.NewDefaultLogger(false)))
    if err != nil {
        log.Fatal(err)
    }
    defer f.Close()

    var s scale.Scale = f
    data := make(chan scale.DataPoint, 64)
    s.SetDataChannel(data)
    select {
    case d := <-data:
        log.Printf("%s: %.2f %s", d.TimeStamp, d.Weight, d.Unit)
    case <-time.After(30 * time.Second):
        log.Printf("No fresh reading; status: %v", s.ConnectionStatus())
    }
}
```

For a plaintext broker on a trusted network, the minimal configuration is:

```go
s, err := felicita.New(felicita.WithMQTT(felicita.MQTTConfig{
    BrokerURL: "tcp://localhost:1883",
}))
```

- Use `tcp://host:port` or `ssl://host:port` without embedded credentials.
  TLS verifies the server name and system trust roots. `CAFile` optionally
  adds PEM roots for `ssl`. Supply a unique `ClientID` per process or leave
  it empty. The default prefix is `ble/felicita`; omit leading/trailing
  slashes, empty levels and MQTT wildcards.
- `New` validates configuration synchronously. The client connects and
  resubscribes in the background with bounded backoff. It starts in
  `StateScanning`. A fresh, valid `P/notify` frame establishes `StateConnected`;
  a retained `P/connected=true` alone does not. `false`, broker loss or about
  10 seconds of silence disconnects an active stream. The next valid frame
  reconnects it. `WithForceBuzzerSettingOnConnect(felicita.BuzzerSettingOff)`
  optionally adjusts the touch buzzer once per stream.
- `P/notify` carries raw FFE1 bytes. Each sample gets a Go receipt timestamp,
  even for repeated weights. QoS 0 can lose samples. An ordered 512-event queue
  reserves 16 slots for state changes and logs overflow through `WithLogger`.
  Handlers can call `Buzz` synchronously. They must return for shutdown to
  finish; call `Close` outside handlers. Channels remain caller-owned across
  reconnects and shutdown. Closing Go leaves the bridge's BLE link alone.
- Commands require a live stream. Each `P/write/<id>` carries one non-retained
  byte. `WriteTimeout` (zero defaults to 5 seconds) covers publish and the
  matching `P/write_result/<id>` reply together. Only `ok` confirms the GATT
  write. `Buzz` additionally waits for flag feedback after each toggle.
  A timeout can mean the command executed but the reply was lost. Commands
  are never automatically retried or replayed.
- Use one bridge and one command producer per prefix `P`. Restrict publish
  access to `P/write/+` to that controller and never retain commands: a live
  retained publish can arrive with the retain bit cleared. Synchronize both
  clocks; the bridge accepts command IDs within ±10 seconds.

Run `go test ./pkg/felicita -run '^TestLocalBrokerSmoke$'` for a loopback
MQTT broker and mock scale test. It requires no installed broker or hardware.

### Test the bridge without brew

Stop other command producers for this prefix. From the repository root, start
the logger in read-only mode:

```sh
go run ./cmd/logger -mqtt-broker tcp://localhost:1883
```

For authenticated TLS set `MQTT_USERNAME` and `MQTT_PASSWORD` in the
environment. Set `MQTT_CA_FILE` for a private CA. To exercise writes as well:

```sh
go run ./cmd/logger -mqtt-broker ssl://mqtt.example.org:8883 \
  -mqtt-prefix ble/felicita -interactive
```

Wait for `scale connected`, then type one command per line:

| Commands | What to check |
| --- | --- |
| `status`, `help`, `quit` | Current connection, command list, clean shutdown |
| `tare` | Weight returns to zero |
| `buzz 1`, `buzz 2` | One or two beeps; `touch` returns to its initial value |
| `toggle-buzzer`, `toggle-precision` | Touch flag or display precision changes |
| `unit oz`, `unit g` | Subsequent readings use the selected unit |
| `timer start`, `timer stop`, `timer reset` | Timer on the scale and elapsed time in the log |

Power-cycle the scale and check that readings resume in the same process.
Use `-force-buzzer on` or `-force-buzzer off` to test automatic adjustment
on each connection; this can send a command even without `-interactive`.
`-mqtt-client-id` and `-mqtt-write-timeout` override the generated ID and
5-second deadline. Press Ctrl+C to exit in either mode.

For a silent `buzz 1`, add `-debug -quiet` to the interactive command.
`status` reads local state. A complete `buzz 1` requires two `0x42` writes,
each with its own `ok` bridge reply and a change of the touch flag (FFE1
byte 14, zero-based). `0x22` means enabled; the captured off value is `0x55`.
If publish completes without a reply, check the matching `P/write/<id>` and
`P/write_result/<id>` in the broker and bridge logs, including topic permissions.
If both replies arrive and the flag changes twice, the protocol sequence
completed; it cannot confirm audible sound.

## Local Bluetooth example
```go
// Initialize a simple logger for convenience
log := logrus.StandardLogger()

// Initialize a new Felicita bluetooth scale
s, err := felicita.New()
if err != nil {
	log.Fatalf("Error opening Felicita scale: %s", err)
}

// Start up the REST API on port 8090 (all interfaces)
api.New(s, ":8090")

// Set a data channel to continuously log incoming data
dataChan := make(chan scale.DataPoint, 256)
s.SetDataChannel(dataChan)

// Setup a state handler to notify upon connection status change
s.SetStateChangeHandler(func(status scale.ConnectionStatus) {
	log.Warnf("State change: %v", status)
})

// Setup a signal channel to gracefully disconnect the bluetooth device upon termination
sigChan := make(chan os.Signal)
signal.Notify(sigChan, syscall.SIGTERM)
signal.Notify(sigChan, os.Interrupt)
go func() {
	<-sigChan
	log.Infof("Got signal, terminating connection to device")
	s.Close()
	os.Exit(0)
}()

for v := range dataChan {
	log.Warnf("Read DATA from Channel: %v, %v, %v, %v, %v", v, s.ConnectionStatus(), s.BatteryLevel(), s.IsBuzzingOnTouch(), s.ElapsedTime())
}
```
For additional examples please refer to the `cmd` folder.
