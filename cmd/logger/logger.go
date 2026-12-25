package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
)

func main() {
	if err := run(); err != nil {
		scale.NewDefaultLogger(false).Fatal(err)
	}
}

func run() error {
	var (
		cfg                       felicita.MQTTConfig
		name, addr, touch         string
		interactive, debug, quiet bool
	)

	flag.StringVar(&name, "name", "FELICITA", "local Bluetooth peripheral name")
	flag.StringVar(&addr, "addr", "", "local Bluetooth address (MAC on Linux, UUID on macOS)")
	flag.StringVar(&cfg.BrokerURL, "mqtt-broker", "", "use MQTT instead of Bluetooth: tcp://host:1883 or ssl://host:8883 (credentials: MQTT_USERNAME and MQTT_PASSWORD)")
	flag.StringVar(&cfg.TopicPrefix, "mqtt-prefix", "ble/felicita", "bridge topic prefix")
	flag.StringVar(&cfg.ClientID, "mqtt-client-id", "", "unique MQTT client ID (generated if omitted)")
	flag.StringVar(&cfg.CAFile, "mqtt-ca", "", "extra PEM trust roots for ssl (defaults to MQTT_CA_FILE)")
	flag.DurationVar(&cfg.WriteTimeout, "mqtt-write-timeout", 5*time.Second, "deadline per MQTT command including bridge reply")
	flag.StringVar(&touch, "force-buzzer", "", "set touch buzzer on each connection: on or off")
	flag.BoolVar(&interactive, "interactive", false, "accept scale commands on stdin")
	flag.BoolVar(&debug, "debug", false, "trace MQTT command IDs, bridge replies and buzzer feedback")
	flag.BoolVar(&quiet, "quiet", false, "hide individual readings while testing commands")
	flag.Parse()

	if flag.NArg() != 0 {
		return errors.New("unexpected positional arguments; see -help")
	}

	logger := scale.NewDefaultLogger(debug)
	opts := []func(*felicita.Felicita){felicita.WithLogger(logger)}

	// Only explicit Bluetooth selectors conflict with MQTT. Any MQTT flag
	// selects the bridge, so a missing URL cannot accidentally open GATT.
	var remote bool

	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "name":
			opts = append(opts, felicita.WithDeviceName(name))
		case "addr":
			opts = append(opts, felicita.WithDeviceID(addr))
		default:
			remote = remote || strings.HasPrefix(f.Name, "mqtt-")
		}
	})

	transport := "Bluetooth"

	if remote {
		if cfg.BrokerURL == "" {
			return errors.New("-mqtt-broker is required with MQTT options")
		}

		if cfg.CAFile == "" {
			cfg.CAFile = os.Getenv("MQTT_CA_FILE")
		}

		cfg.Username = os.Getenv("MQTT_USERNAME")
		cfg.Password = os.Getenv("MQTT_PASSWORD")

		opts = append(opts, felicita.WithMQTT(cfg))
		transport = "MQTT"
	}

	switch setting := strings.ToUpper(touch); setting {
	case "":
	case felicita.BuzzerSettingOn, felicita.BuzzerSettingOff:
		opts = append(opts, felicita.WithForceBuzzerSettingOnConnect(felicita.BuzzerSetting(setting)))
	default:
		return errors.New("-force-buzzer must be on or off")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s, err := felicita.New(opts...)
	if err != nil {
		return fmt.Errorf("initialize Felicita over %s: %w", transport, err)
	}

	logger.Infof("Felicita over %s", transport)
	s.SetStateChangeHandler(func(st scale.ConnectionStatus) {
		logStatus(logger, st)
	})
	logStatus(logger, s.ConnectionStatus())

	if !quiet {
		s.SetDataHandler(func(d scale.DataPoint) {
			logger.Infof("%s %.2f %s battery=%.0f%% raw=%d touch=%t timer=%s",
				d.TimeStamp.Format(time.RFC3339Nano), d.Weight, d.Unit, 100*s.BatteryLevel(),
				s.BatteryLevelRaw(), s.IsBuzzingOnTouch(), s.ElapsedTime().Round(time.Millisecond))
		})
	}

	if interactive {
		// Interrupt an in-flight command even when stdin is idle. Close is
		// idempotent; the final call below also waits for shutdown.
		cancelClose := context.AfterFunc(ctx, func() { _ = s.Close() })
		err = console(ctx, s, logger, os.Stdin)

		cancelClose()
	} else {
		logger.Info("stdin commands disabled; use -interactive to send commands")
		<-ctx.Done()
	}

	return errors.Join(err, s.Close())
}

func logStatus(logger scale.Logger, st scale.ConnectionStatus) {
	switch st.State {
	case scale.StateScanning:
		logger.Info("waiting for scale")
	case scale.StateConnected:
		logger.Info("scale connected")
	case scale.StateDisconnected:
		if st.Error != nil {
			logger.Warnf("scale disconnected: %v", st.Error)
			return
		}

		logger.Info("scale disconnected")
	}
}

const help = "commands: status, tare, buzz 1, buzz 2, toggle-buzzer, toggle-precision, unit g, unit oz, timer start, timer stop, timer reset, help, quit"

func console(ctx context.Context, s scale.Scale, logger scale.Logger, input io.Reader) error {
	logger.Info(help)

	// Terminal reads can block until the process exits. Only the main
	// goroutine touches the scale, and commands are never queued offline.
	lines := make(chan string)
	scanner := bufio.NewScanner(input)

	go func() {
		defer close(lines)

		for scanner.Scan() {
			cmd := strings.Join(strings.Fields(scanner.Text()), " ")
			if cmd == "quit" {
				return
			}

			select {
			case lines <- cmd:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case cmd, ok := <-lines:
			if !ok {
				return scanner.Err()
			}

			switch cmd {
			case "":
			case "help":
				logger.Info(help)
			case "status":
				logStatus(logger, s.ConnectionStatus())
				logger.Infof("touch=%t", s.IsBuzzingOnTouch())
			default:
				logger.Info("processing console command")

				if err := execute(s, cmd); err != nil {
					logger.Warnf("command failed: %v", err)
					continue
				}

				logger.Infof("%s: ok", cmd)
			}
		}
	}
}

func execute(s scale.Scale, cmd string) error {
	if s.ConnectionStatus().State != scale.StateConnected {
		return errors.New("scale is not connected")
	}

	switch cmd {
	case "tare":
		return s.Tare()
	case "buzz 1":
		return s.Buzz(1)
	case "buzz 2":
		return s.Buzz(2)
	case "toggle-buzzer":
		return s.ToggleBuzzingOnTouch()
	case "toggle-precision":
		return s.TogglePrecision()
	case "unit g":
		return s.SetUnit(scale.UnitGrams)
	case "unit oz":
		return s.SetUnit(scale.UnitOz)
	case "timer start":
		return s.StartTimer()
	case "timer stop":
		return s.StopTimer()
	case "timer reset":
		return s.ResetTimer()
	default:
		return errors.New("unknown command; type help")
	}
}
