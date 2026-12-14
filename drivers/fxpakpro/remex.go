package fxpakpro

// Use of Remex by the Device (see package remex).
//
// Memory reads and writes go through a Remex session when the firmware supports
// it, and so do file operations when the device also offers the filesystem
// opcodes (hello features bit 0), and so do INFO, reset, return to menu and
// boot when the device offers their opcodes (features bits 1-4). Firmware
// without them still needs the legacy commands, so the Device switches modes
// on demand:
//
//   - A Remex operation enters Remex if no session is active (Enter below).
//     The session holds d.port for as long as it is active, so no legacy
//     transaction can touch the port while the Remex reader is running.
//   - A legacy transaction first ends any session with $00 (see transact),
//     which releases d.port once the device has acknowledged and the reader has
//     stopped.
//
// Both kinds of operation hold the embedded remex.Device's operation lock
// (lockOp), so a mode switch never races another operation.
//
// If the firmware has no Remex, the port is remembered as legacy-only and the
// legacy path is used from then on.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/alttpo/snes-devices/remex"
)

// remexEnabled is whether the driver tries Remex at all (fxpakpro_remex).
var remexEnabled = true

// remexUnsupported remembers ports whose firmware has no Remex, so that reopening
// the device does not probe again. Keyed by port name.
var remexUnsupported sync.Map

// remexFeatures remembers the hello features of each port that has entered
// Remex, keyed by port name.
var remexFeatures sync.Map

// remexOptions are the remex.Options for the device on portName.
func remexOptions(portName string) remex.Options {
	return remex.Options{
		Name:     driverName,
		Port:     portName,
		Timeouts: remexTimeouts,
		Debug:    debugLog,
		KnownFeatures: func() (uint32, bool) {
			f, ok := remexFeatures.Load(portName)
			if !ok {
				return 0, false
			}
			return f.(uint32), true
		},
	}
}

// remexTimeouts are the driver's timeouts, as they are configured now.
func remexTimeouts() remex.Timeouts {
	return remex.Timeouts{NoData: noDataTimeout, Write: writeTimeout, HonorCallerDeadline: honorCallerDeadline}
}

func (d *Device) remexWanted() bool {
	if !remexEnabled || d.portName == "" {
		return false
	}
	_, unsupported := remexUnsupported.Load(d.portName)
	return !unsupported
}

// Enter implements remex.Link: it enters Remex on the serial port, unless the
// firmware is known to have none, and holds d.port for the session.
func (d *Device) Enter(ctx context.Context, withBreak bool, onEnd func(err error)) (*remex.Session, error) {
	if !d.remexWanted() {
		return nil, nil
	}

	// Wait for any abandoned legacy transaction to finish draining.
	if err := d.port.LockContext(ctx); err != nil {
		return nil, d.callerGaveUp("remex", "while waiting for an earlier abandoned command to finish", err)
	}
	if d.drainErr != nil {
		derr := d.drainErr
		d.port.Unlock()
		return nil, d.FatalError(fmt.Errorf("device stream is out of step after an abandoned command failed to finish: %w", derr))
	}

	// The session holds d.port until its reader stops.
	s, err := remex.Enter(d.f, withBreak, d.Device.Options(), func(err error) {
		d.port.Unlock()
		onEnd(err)
	})
	switch {
	case err == nil:
		remexFeatures.Store(d.portName, s.Hello().Features)
		return s, nil

	case errors.Is(err, remex.ErrUnsupported):
		// The port is still in step for legacy.
		d.port.Unlock()
		log.Printf("%s: %s: %v; using the legacy protocol\n", driverName, d.portName, err)
		remexUnsupported.Store(d.portName, true)
		return nil, nil

	case errors.Is(err, remex.ErrNoHello):
		// The legacy stream state is unknown. The spec says to close and
		// reopen the port (a DTR reset) before using legacy; returning a
		// fatal error has SNI do exactly that, and the reopened device will
		// not probe again.
		d.port.Unlock()
		log.Printf("%s: %s: %v; using the legacy protocol after reopening the port\n", driverName, d.portName, err)
		remexUnsupported.Store(d.portName, true)
		d.f.Abandon()
		return nil, d.FatalError(err)

	default:
		d.port.Unlock()
		if !d.IsClosed() {
			d.f.Abandon()
		}
		return nil, d.FatalError(err)
	}
}
