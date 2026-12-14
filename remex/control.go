package remex

// Console control and device information through Remex ($04-$07, REMEX.md
// section 15), when the device offers the opcode (hello features bits 1-4).
//
// The Try methods report ok false, with no error, when the request should go
// through the driver's legacy command instead; a driver with no legacy
// protocol uses the plain methods, which report Unimplemented then.

import (
	"context"
	"fmt"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// control sends one request op when the device offers feature, and waits for
// its response. ok is false, with no error, when the device does not offer
// it, or, for a driver with a legacy protocol, no session is open and no
// earlier hello said that it does.
func (d *Device) control(ctx context.Context, what string, feature uint32, op uint8, payload ...[]byte) (p []byte, ok bool, err error) {
	var c *pendingCall
	err = func() error {
		ctx, unlock, err := d.LockOp(ctx, what)
		if err != nil {
			return err
		}
		defer unlock()
		// With a legacy protocol, Remex is entered for this only when it is
		// known to help: with no session open, firmware whose features are
		// not yet known (or lack the opcode) gets the legacy command, rather
		// than an escape and an exit around it.
		if d.opts.KnownFeatures != nil && d.st.session == nil {
			if f, known := d.opts.KnownFeatures(); !known || f&feature != feature {
				return nil
			}
		}
		s, err := d.EnsureSession(ctx)
		if err != nil {
			return err
		}
		if s == nil || !s.Hello().has(feature) {
			return nil
		}
		ok = true
		if c, err = s.start(op, payload...); err != nil {
			return d.requestError(what, err)
		}
		return nil
	}()
	if err != nil || !ok {
		return nil, ok, err
	}
	// the response may take a while (a boot loads the ROM): wait without
	// holding the device, as file reads do
	p, err = c.wait(ctx)
	return p, true, d.requestError(what, err)
}

func (d *Device) unimplemented(what string) error {
	return d.NonFatalError(devices.WithCode(codes.Unimplemented,
		fmt.Errorf("%s: the device does not offer it over Remex", what)))
}

// TryResetSystem resets the SNES with $05.
func (d *Device) TryResetSystem(ctx context.Context) (ok bool, err error) {
	_, ok, err = d.control(ctx, "reset", FeatureReset, opReset)
	return
}

// TryResetToMenu returns to the menu with $06.
func (d *Device) TryResetToMenu(ctx context.Context) (ok bool, err error) {
	_, ok, err = d.control(ctx, "menu_reset", FeatureMenuReset, opMenuReset)
	return
}

// TryBootFile boots the ROM file at path with $07. path is as legacy clients
// give it (see LegacyPath).
func (d *Device) TryBootFile(ctx context.Context, path string) (ok bool, err error) {
	p, err := bootPayload(LegacyPath(path))
	if err != nil {
		return false, d.NonFatalError(devices.WithCode(codes.InvalidArgument, err))
	}
	_, ok, err = d.control(ctx, "boot", FeatureBoot, opBoot, p)
	return
}

// TryInfo reads the device information with $04.
func (d *Device) TryInfo(ctx context.Context) (info DeviceInfo, ok bool, err error) {
	p, ok, err := d.control(ctx, "info", FeatureInfo, opInfo)
	if !ok || err != nil {
		return info, ok, err
	}
	if info, err = parseDeviceInfo(p); err != nil {
		err = d.FatalError(err)
	}
	return info, true, err
}

func (d *Device) ResetSystem(ctx context.Context) error {
	if ok, err := d.TryResetSystem(ctx); ok || err != nil {
		return err
	}
	return d.unimplemented("reset")
}

func (d *Device) ResetToMenu(ctx context.Context) error {
	if ok, err := d.TryResetToMenu(ctx); ok || err != nil {
		return err
	}
	return d.unimplemented("menu_reset")
}

func (d *Device) BootFile(ctx context.Context, path string) error {
	if ok, err := d.TryBootFile(ctx, path); ok || err != nil {
		return err
	}
	return d.unimplemented("boot")
}

// FetchFields reads the device information with $04 when the device offers
// it; otherwise the firmware version comes from the hello, and the ROM name
// is unknown.
func (d *Device) FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error) {
	info, ok, err := d.TryInfo(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		err = d.withSession(ctx, func(_ context.Context, s *Session) error {
			info = DeviceInfo{
				Version: fmt.Sprintf("%08X", s.Hello().FWVersion),
				Name:    "Remex device",
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, field := range fields {
		switch field {
		case sni.Field_DeviceName:
			values = append(values, info.Name)
		case sni.Field_DeviceVersion:
			values = append(values, info.Version)
		case sni.Field_RomFileName:
			values = append(values, info.ROM)
		default:
			// unknown value; append empty string to maintain index association:
			values = append(values, "")
		}
	}
	return
}
