package remex

import (
	"context"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	rx "github.com/alttpo/snes-devices/remex"
)

// testDriver opens devices for the tests, without registering.
var testDriver = newDriver()

// withSession runs fn with d's session, holding the device.
func withSession(d *Device, ctx context.Context, fn func(ctx context.Context, s *rx.Session) error) error {
	ctx, unlock, err := d.LockOp(ctx, "test")
	if err != nil {
		return err
	}
	defer unlock()
	s, err := d.EnsureSession(ctx)
	if err != nil {
		return err
	}
	return fn(ctx, s)
}

func fxpakAddr(a uint32) devices.AddressTuple {
	return devices.AddressTuple{Address: a, AddressSpace: sni.AddressSpace_FxPakPro, MemoryMapping: sni.MemoryMapping_LoROM}
}
