package felicita

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fako1024/btscale/pkg/scale"
	"github.com/fako1024/gatt"
	"github.com/fatih/stopwatch"
)

const (
	defaultDeviceName  = "FELICITA"
	dataService        = "ffe0"
	dataCharacteristic = "ffe1"

	minBatteryLevel = 129.
	maxBatteryLevel = 158.

	cmdStartTimer = 0x52
	cmdStopTimer  = 0x53
	cmdResetTimer = 0x43

	cmdToggleBuzzer    = 0x42
	cmdTogglePrecision = 0x44
	cmdTare            = 0x54
	cmdToggleUnit      = 0x55

	btSettleDelay   = 50 * time.Millisecond
	btSettleRetries = 100
)

var _ scale.Scale = (*Felicita)(nil)

// Felicita denotes a Felicita bluetooth scale
type Felicita struct {
	btPeripheral                gatt.Peripheral
	btDevice                    gatt.Device
	logger                      scale.Logger
	closeErr                    error
	commands                    chan struct{}
	btCharacteristic            *gatt.Characteristic
	remote                      *mqttTransport
	dataChan                    chan scale.DataPoint
	stateChangeHandler          func(status scale.ConnectionStatus)
	doneChan                    chan struct{}
	releasePeripheral           chan struct{}
	dataHandler                 func(data scale.DataPoint)
	mqttConfig                  *MQTTConfig
	timer                       *stopwatch.Stopwatch
	stateChangeChan             chan scale.ConnectionStatus
	connectionStatus            scale.ConnectionStatus
	unit                        scale.Unit
	forceBuzzerSettingOnConnect BuzzerSetting
	deviceName                  string
	deviceID                    string
	mqttSelections              int
	closeOnce                   sync.Once
	mu                          sync.Mutex
	hasReceivedData             bool
	signalFlag                  byte
	batteryLevel                byte
	closed                      bool
	localOption                 bool
}

// New instantiates a new Felicita struct, executing functional options, if any
func New(options ...func(*Felicita)) (*Felicita, error) {
	return newScale(gatt.NewDevice, options...)
}

func newScale(open func(...gatt.Option) (gatt.Device, error), options ...func(*Felicita)) (*Felicita, error) {
	// Initialize a new instance of a Felicita scale
	f := &Felicita{
		deviceName: defaultDeviceName,
		doneChan:   make(chan struct{}),
		commands:   make(chan struct{}, 1),
		logger:     &scale.NullLogger{},
	}

	// Execute functional options (if any), see options.go for implementation
	for _, option := range options {
		option(f)
	}

	if f.mqttConfig != nil {
		if f.localOption || f.mqttSelections != 1 {
			return nil, errors.New("select MQTT once and omit local Bluetooth device options")
		}

		if err := f.startMQTT(*f.mqttConfig); err != nil {
			return nil, err
		}

		return f, nil
	}

	// Initialize a new GATT device (if not provided as option)
	f.releasePeripheral = make(chan struct{})

	if f.btDevice == nil {
		btDevice, err := open(defaultBTClientOptions...)
		if err != nil {
			return nil, err
		}

		f.btDevice = btDevice
	}

	return f, f.subscribe()
}

// ConnectionStatus returns the current status of the bluetooth device
func (f *Felicita) ConnectionStatus() scale.ConnectionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.connectionStatus
}

// IsBuzzingOnTouch returns if the scale buzzer is turned on or not (on user interaction)
func (f *Felicita) IsBuzzingOnTouch() bool {
	return parseSignalFlag(f.rawSignalFlag())
}

func (f *Felicita) rawSignalFlag() byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.signalFlag
}

// BatteryLevel returns the current battery level
func (f *Felicita) BatteryLevel() float64 {
	return parseBatteryLevel(byte(f.BatteryLevelRaw()))
}

// BatteryLevelRaw returns the current battery level in its raw form
func (f *Felicita) BatteryLevelRaw() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return int(f.batteryLevel)
}

// Unit returns the current weight unit
func (f *Felicita) Unit() scale.Unit {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.unit
}

// SetStateChangeHandler defines a handler function that is called upon state change
func (f *Felicita) SetStateChangeHandler(fn func(status scale.ConnectionStatus)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stateChangeHandler = fn
}

// SetStateChangeChannel defines a handler function that is called upon state change
func (f *Felicita) SetStateChangeChannel(ch chan scale.ConnectionStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stateChangeChan = ch
}

// SetDataHandler defines a handler function that is called upon retrieval of data
func (f *Felicita) SetDataHandler(fn func(data scale.DataPoint)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.dataHandler = fn
}

// SetDataChannel defines a handler function that is called upon retrieval of data
func (f *Felicita) SetDataChannel(ch chan scale.DataPoint) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.dataChan = ch
}

// Tare tares the scale
func (f *Felicita) Tare() error {
	return f.write(cmdTare)
}

// Buzz requests the scale to beep / buzz n times
func (f *Felicita) Buzz(n int) error {
	if n <= 0 {
		return fmt.Errorf("invalid number of beeps requested: %d", n)
	}

	return f.sequence(nil, func(c command) error {
		initial := f.IsBuzzingOnTouch()
		// Enabling touch produces a beep. Restore the initial state after
		// each pair, stopping immediately on ambiguous writes or feedback.
		for i := 0; i < n; i++ {
			if err := c.toggleAndWait(!initial); err != nil {
				return err
			}

			if err := c.toggleAndWait(initial); err != nil {
				return err
			}
		}

		return nil
	})
}

// ToggleBuzzingOnTouch turns the buzzer (on user interaction) on / off
func (f *Felicita) ToggleBuzzingOnTouch() error {
	return f.write(cmdToggleBuzzer)
}

// SetUnit changes the weight unit from / to g / oz
func (f *Felicita) SetUnit(unit scale.Unit) error {
	return f.sequence(nil, func(c command) error {
		if current := f.Unit(); current != scale.UnitUnknown && current == unit {
			return nil
		}

		return c.send(cmdToggleUnit)
	})
}

// TogglePrecision toggles the weight precision between 0.1 and 0.01
func (f *Felicita) TogglePrecision() error {
	return f.write(cmdTogglePrecision)
}

// StartTimer starts the timer / stopwatch
func (f *Felicita) StartTimer() error {
	return f.write(cmdStartTimer)
}

// StopTimer stops the timer / stopwatch
func (f *Felicita) StopTimer() error {
	return f.write(cmdStopTimer)
}

// ResetTimer resets the timer / stopwatch
func (f *Felicita) ResetTimer() error {
	return f.write(cmdResetTimer)
}

// ElapsedTime returns the current timer value
func (f *Felicita) ElapsedTime() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.timer != nil {
		return f.timer.ElapsedTime()
	}

	return 0
}

// Close terminates the connection to the device
func (f *Felicita) Close() error {
	f.closeOnce.Do(func() {
		if f.remote != nil {
			f.remote.stop()
			return
		}

		f.mu.Lock()
		f.closed = true
		close(f.doneChan)
		f.mu.Unlock()

		_ = f.btDevice.StopScanning()
		f.closeErr = f.btDevice.RemoveAllServices()
	})

	return f.closeErr
}

////////////////////////////////////////////////////////////////////////////////

func (f *Felicita) subscribe() error {
	// Register handlers
	f.btDevice.Handle(
		gatt.AddPeripheralDiscovered(f.genOnPeriphDiscovered()),
		gatt.AddPeripheralConnected(f.onPeriphConnected),
		gatt.AddPeripheralDisconnected(f.onPeriphDisconnected),
	)

	// Initialize the device
	return f.btDevice.Init(f.onStateChanged)
}

func (f *Felicita) setStatus(state scale.State, err error) {
	status := scale.ConnectionStatus{
		State: state,
		Error: err,
	}

	f.mu.Lock()
	f.connectionStatus = status
	f.mu.Unlock()
	f.deliverStatus(status)
}

func (f *Felicita) deliverStatus(status scale.ConnectionStatus) {
	f.mu.Lock()
	handler, ch := f.stateChangeHandler, f.stateChangeChan
	f.mu.Unlock()

	if handler != nil {
		handler(status)
	}

	// Put state change on channel, if any
	if ch != nil {
		select {
		case ch <- status:
		default:
		}
	}
}

func (f *Felicita) write(cmd byte) error {
	return f.sequence(nil, func(c command) error {
		if err := c.send(cmd); err != nil {
			return err
		}

		f.mu.Lock()
		defer f.mu.Unlock()

		switch cmd {
		case cmdStartTimer:
			if f.timer == nil {
				f.timer = stopwatch.Start(0)
			} else {
				f.timer.Start(0)
			}
		case cmdStopTimer:
			if f.timer != nil {
				f.timer.Stop()
			}
		case cmdResetTimer:
			if f.timer != nil {
				f.timer.Reset()
			}
		}

		return nil
	})
}

type command struct {
	*Felicita
	lost <-chan struct{}
}

var errOffline = errors.New("scale disconnected")

// Pin even queued commands to the original stream, including all buzzer steps.
func (f *Felicita) sequence(link <-chan struct{}, run func(command) error) error {
	if f.remote != nil && link == nil {
		f.mu.Lock()
		link = f.remote.link
		f.mu.Unlock()

		if link == nil {
			return errOffline
		}
	}

	select {
	case f.commands <- struct{}{}:
		defer func() { <-f.commands }()
	case <-link:
		return errOffline
	case <-f.doneChan:
		return errOffline
	}

	select {
	case <-link:
		return errOffline
	case <-f.doneChan:
		return errOffline
	default:
		return run(command{f, link})
	}
}

func (c command) send(cmd byte) error {
	if c.remote != nil {
		return c.remote.write(c.lost, cmd)
	}

	c.mu.Lock()
	p, characteristic := c.btPeripheral, c.btCharacteristic
	c.mu.Unlock()

	if p == nil || characteristic == nil {
		return errors.New("failed to write to uninitialized device")
	}

	return p.WriteCharacteristic(characteristic, []byte{cmd}, false)
}

////////////////////////////////////////////////////////////////////////////////

func (f *Felicita) onStateChanged(d gatt.Device, s gatt.State) {
	switch s {
	case gatt.StatePoweredOn:
		f.setStatus(scale.StateScanning, nil)

		if err := d.Scan([]gatt.UUID{}, false); err != nil {
			f.logger.Warnf("failed to enable initial scanning: %s", err)
		}

		return
	case gatt.StatePoweredOff:
		f.setStatus(scale.StateDisconnected, nil)
		return
	default:
		if err := d.StopScanning(); err != nil {
			f.logger.Warnf("failed to stop initial scanning: %s", err)
		}
	}
}

func (f *Felicita) genOnPeriphDiscovered() func(p gatt.Peripheral, arg2 *gatt.Advertisement, arg3 int) {
	return func(p gatt.Peripheral, arg2 *gatt.Advertisement, arg3 int) {
		f.logger.Debugf("discovered device `%s/%s`", p.Name(), p.ID())

		if !f.thisDevice(p) {
			return
		}

		f.logger.Debugf("connecting device `%s/%s`", p.Name(), p.ID())

		// Stop scanning once we've got the peripheral we're looking for.
		if err := p.Device().StopScanning(); err != nil {
			f.logger.Warnf("failed to stop initial scanning: %s", err)
		}

		if err := p.Device().Connect(p); err != nil {
			f.logger.Errorf("Failed to connect device `%s/%s`: %s", p.Name(), p.ID(), err)
		}

		f.logger.Debugf("connected device `%s/%s`", p.Name(), p.ID())
	}
}

func (f *Felicita) onPeriphConnected(p gatt.Peripheral, connErr error) {
	if !f.thisDevice(p) {
		return
	}

	f.logger.Debugf("connected peripheral `%s/%s`", p.Name(), p.ID())

	f.setStatus(scale.StateConnected, nil)

	defer func() {
		_ = p.Device().CancelConnection(p)

		f.setStatus(scale.StateDisconnected, connErr)
	}()

	// Set connection MTU
	if err := p.SetMTU(500); err != nil {
		connErr = fmt.Errorf("failed to set MTU: %w", err)
		return
	}

	// Discover services
	ss, err := p.DiscoverServices(nil)
	if err != nil {
		connErr = fmt.Errorf("failed to discover services: %w", err)
		return
	}

	for _, s := range ss {
		if s.UUID().String() == dataService {
			// Discover characteristics
			cs, err := p.DiscoverCharacteristics(nil, s)
			if err != nil {
				connErr = fmt.Errorf("failed to discover characteristics: %w", err)
				return
			}

			for _, c := range cs {
				if c.UUID().String() == dataCharacteristic {
					f.mu.Lock()
					f.btPeripheral = p
					f.btCharacteristic = c
					f.mu.Unlock()

					// Discover descriptors
					_, err := p.DiscoverDescriptors(nil, c)
					if err != nil {
						connErr = fmt.Errorf("failed to discover descriptors: %w", err)
						return
					}

					if err := p.SetNotifyValue(c, f.receiveData); err != nil {
						connErr = fmt.Errorf("failed to subscribe characteristic: %w", err)
						return
					}
				}
			}
		}
	}

	f.logger.Debugf("waiting to release peripheral `%s/%s`", p.Name(), p.ID())

	select {
	case <-f.doneChan:
	case <-f.releasePeripheral:
	}

	f.logger.Debugf("released peripheral `%s/%s`", p.Name(), p.ID())
}

func (f *Felicita) onPeriphDisconnected(p gatt.Peripheral, _ error) {
	if !f.thisDevice(p) {
		return
	}

	f.disconnect()
	f.logger.Debugf("disconnected peripheral `%s/%s`", p.Name(), p.ID())

	time.Sleep(100 * time.Millisecond)
	f.setStatus(scale.StateScanning, nil)

	if err := f.btDevice.Scan([]gatt.UUID{}, false); err != nil {
		f.logger.Warnf("failed to re-enable scanning after disconnect: %s", err)
	}
}

func (f *Felicita) thisDevice(p gatt.Peripheral) bool {
	// Check if name and / or device ID have been overridden
	if f.deviceID != "" && strings.EqualFold(p.ID(), f.deviceID) {
		return true
	}

	return strings.EqualFold(p.Name(), f.deviceName)
}

func (f *Felicita) disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return
	}

	f.hasReceivedData = false
	select {
	case f.releasePeripheral <- struct{}{}:
	default:
	}
}

func (f *Felicita) receiveData(_ *gatt.Characteristic, req []byte, err error) {
	if err != nil {
		return
	}

	s, ok := decode(req, time.Now())
	if !ok {
		return
	}

	f.mu.Lock()
	first := f.apply(s)
	f.mu.Unlock()

	if first {
		f.forceBuzzerSetting(nil)
	}

	f.deliverData(s.point)
}

type sample struct {
	point   scale.DataPoint
	battery byte
	flag    byte
}

func decode(req []byte, received time.Time) (sample, bool) {
	if len(req) != 18 {
		return sample{}, false
	}

	weight, err := strconv.ParseFloat(string(req[2:9]), 64)
	if err != nil {
		return sample{}, false
	}

	return sample{
		point:   scale.DataPoint{TimeStamp: received, Weight: weight / 100, Unit: parseUnit(req[9:11])},
		battery: req[15],
		flag:    req[14],
	}, true
}

// apply updates feedback before delivery. Caller holds mu.
func (f *Felicita) apply(s sample) bool {
	first := !f.hasReceivedData
	f.hasReceivedData = true
	f.batteryLevel = s.battery
	f.signalFlag = s.flag
	f.unit = s.point.Unit

	return first
}

func (f *Felicita) deliverData(point scale.DataPoint) {
	f.mu.Lock()
	handler, ch := f.dataHandler, f.dataChan
	f.mu.Unlock()

	if handler != nil {
		handler(point)
	}

	if ch != nil {
		select {
		case ch <- point:
		case <-f.doneChan:
		}
	}
}

func (c command) toggleAndWait(target bool) error {
	c.logger.Debugf("buzzer: flag=0x%02x, requesting touch=%t", c.rawSignalFlag(), target)

	if err := c.send(cmdToggleBuzzer); err != nil {
		return fmt.Errorf("toggle buzzer to touch=%t (last flag=0x%02x): %w", target, c.rawSignalFlag(), err)
	}

	if err := c.waitForBuzzer(target); err != nil {
		return fmt.Errorf("buzzer write acknowledged, last flag=0x%02x: %w", c.rawSignalFlag(), err)
	}

	c.logger.Debugf("buzzer feedback: flag=0x%02x, touch=%t", c.rawSignalFlag(), target)

	return nil
}

func (c command) waitForBuzzer(targetState bool) error {
	tick := time.NewTicker(btSettleDelay)
	defer tick.Stop()

	timeout := time.NewTimer(btSettleRetries * btSettleDelay)
	defer timeout.Stop()

	for {
		select {
		case <-c.lost:
			return errOffline
		case <-c.doneChan:
			return errOffline
		default:
		}

		if c.IsBuzzingOnTouch() == targetState {
			return nil
		}

		select {
		case <-c.lost:
			return errOffline
		case <-c.doneChan:
			return errOffline
		case <-tick.C:
		case <-timeout.C:
			return fmt.Errorf("target buzzer state %v was not reached within %v", targetState, btSettleRetries*btSettleDelay)
		}
	}
}

func (f *Felicita) forceBuzzerSetting(link <-chan struct{}) {
	setting := f.forceBuzzerSettingOnConnect
	if setting != BuzzerSettingOff && setting != BuzzerSettingOn {
		return
	}

	err := f.sequence(link, func(c command) error {
		target := setting == BuzzerSettingOn
		if f.IsBuzzingOnTouch() == target {
			return nil
		}

		if f.remote != nil {
			return c.toggleAndWait(target)
		}

		return c.send(cmdToggleBuzzer)
	})
	if err != nil {
		f.logger.Warnf("failed to force buzzer setting to `%s`: %s", setting, err)
	}
}

////////////////////////////////////////////////////////////////////////////////

func parseUnit(data []byte) scale.Unit {
	if len(data) != 2 {
		return scale.UnitUnknown
	}

	if strings.Contains(strings.ToLower(string(data)), "g") {
		return scale.UnitGrams
	}

	if strings.Contains(strings.ToLower(string(data)), "oz") {
		return scale.UnitOz
	}

	return scale.UnitUnknown
}

func parseBatteryLevel(data byte) float64 {
	val := int(data)
	if val < minBatteryLevel {
		return 0.
	} else if val > maxBatteryLevel {
		return 1.
	}

	return math.Round((float64(val)-minBatteryLevel)/(maxBatteryLevel-minBatteryLevel)*100.) / 100.
}

func parseSignalFlag(data byte) bool {
	return data == 0x22
}
