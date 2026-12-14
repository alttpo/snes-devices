package remex

import (
	"context"
	"fmt"

	"github.com/alttpo/snes-devices/devices"
	rx "github.com/alttpo/snes-devices/remex"
	"google.golang.org/grpc/codes"
)

// Device is an emulator on TCP that speaks only Remex. Every operation is the
// embedded rx.Device's; Device supplies the port.
type Device struct {
	*rx.Device

	port *tcpPort
	host string
}

func newDevice(p *tcpPort, host string) *Device {
	d := &Device{port: p, host: host}
	d.Device = rx.NewDevice(d, rx.Options{
		Name:     driverName,
		Port:     host,
		Timeouts: func() rx.Timeouts { return timeouts },
		Debug:    debugLog,
	})
	return d
}

// Init enters Remex, which is the health check.
func (d *Device) Init() error {
	return d.Device.Start()
}

// Enter implements rx.Link.
func (d *Device) Enter(ctx context.Context, withBreak bool, onEnd func(err error)) (*rx.Session, error) {
	s, err := rx.Enter(d.port, withBreak, d.Device.Options(), onEnd)
	if err != nil {
		_ = d.port.Close()
		return nil, d.FatalError(err)
	}
	features.Store(d.host, s.Hello().Features)
	return s, nil
}

func (d *Device) IsClosed() bool { return d.port.isClosed() }

func (d *Device) Close() error {
	d.Device.Close()
	return d.port.Close()
}

func (d *Device) PauseUnpause(ctx context.Context, pausedState bool) (bool, error) {
	return false, d.NonFatalError(devices.WithCode(codes.Unimplemented, fmt.Errorf("pause is not available over Remex")))
}

func (d *Device) PauseToggle(ctx context.Context) error {
	return d.NonFatalError(devices.WithCode(codes.Unimplemented, fmt.Errorf("pause is not available over Remex")))
}

var _ devices.Device = (*Device)(nil)
