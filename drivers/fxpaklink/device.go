package fxpaklink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/gobwas/ws/wsutil"
	"google.golang.org/grpc/codes"
)

// Device is one cartridge reached through its network link. A single websocket connection is kept open, since
// the Link only accepts a few at a time, and requests are serialized on it.
type Device struct {
	hostPort string

	// busy is a lock that can be abandoned when a context ends; holding its one slot grants use of c.
	busy chan struct{}
	c    *client
	// lastUsed is when c last carried a request. Guarded by busy.
	lastUsed time.Time
	// requested is when an application last asked for something, in Unix nanoseconds.
	requested atomic.Int64
	// heard is when the link last sent something or accepted data, in Unix nanoseconds.
	heard atomic.Int64

	// readQueue holds memory reads waiting to be sent together; see read.
	readMu    sync.Mutex
	readQueue []*readJob

	// stateMu guards the fields below, which are read without waiting for a running request.
	stateMu sync.Mutex
	closed  bool
	name    string   // device name as given by DeviceList
	live    net.Conn // the connection of c, so that Close can end a request that is waiting on it
	// cancelConnect ends the connection being made, so that Close does not wait for it.
	cancelConnect context.CancelFunc

	// closing is closed by Close, to end what waits on an application rather than on the Link: a file whose
	// source gives no data, or whose target takes none.
	closing     chan struct{}
	closingOnce sync.Once
}

func newDevice(hostPort string) *Device {
	return &Device{hostPort: hostPort, busy: make(chan struct{}, 1), closing: make(chan struct{})}
}

// idleProbeAfter is how long a connection may sit unused before a request that cannot be repeated checks that it
// is still there. The Link drops connections of its own (a restart, a connection limit), and a request that finds
// out half way cannot be sent again, so it would fail for no reason of its own.
var idleProbeAfter = 3 * time.Second

// connect opens a connection and attaches to the cartridge behind it.
func connect(ctx context.Context, hostPort string) (c *client, name string, err error) {
	c, err = dial(ctx, hostPort)
	if err != nil {
		return nil, "", err
	}
	stop := c.watch(ctx)
	defer stop()
	defer func() {
		if err != nil {
			_ = c.Close()
			c = nil
		}
	}()

	// AppVersion comes first: SNI also serves this protocol, and asking it for its device list would make a
	// host configured to point back at SNI call itself without end.
	// both are answered at once by the link itself; a link that does not is of no use yet.
	version, err := c.callWithin(replyTimeout, "AppVersion")
	if err != nil {
		return
	}
	if len(version) > 0 && strings.HasPrefix(strings.ToUpper(version[0]), "SNI") {
		forgetAddress(hostPort) // the link's old address may now be another computer's
		err = fmt.Errorf("%s is an SNI server, not a cartridge link", hostPort)
		return
	}
	if len(version) > 0 {
		noteLinkVersion(hostPort, version[0])
	}

	list, err := c.callWithin(replyTimeout, "DeviceList")
	if err != nil {
		return
	}
	if len(list) == 0 {
		err = errNoCartridge
		return
	}
	name = list[0]

	if err = c.send("Name", spaceSNES, "SNI"); err != nil {
		return
	}
	err = c.send("Attach", spaceSNES, name)
	return
}

var errNoCartridge = errors.New("the link reports no cartridge")

func (d *Device) lock(ctx context.Context) error {
	select {
	case d.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Device) unlock() { <-d.busy }

// drop closes the current connection. The lock must be held.
func (d *Device) drop() {
	if d.c != nil {
		_ = d.c.Close()
		d.c = nil
	}
	d.stateMu.Lock()
	d.live = nil
	d.stateMu.Unlock()
}

func (d *Device) ensureConnected(ctx context.Context) (reused bool, err error) {
	if d.c != nil {
		return true, nil
	}
	// Close must not wait for a connection that is still being made, nor let a request run on it afterwards:
	connectCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.stateMu.Lock()
	if d.closed {
		d.stateMu.Unlock()
		return false, devices.DeviceFatal(driverName+": device is closed", nil)
	}
	d.cancelConnect = cancel
	d.stateMu.Unlock()

	c, name, err := connect(connectCtx, d.hostPort)

	d.stateMu.Lock()
	d.cancelConnect = nil
	closed := d.closed
	if err == nil && !closed {
		d.name = name
		d.live = c.conn
	}
	d.stateMu.Unlock()
	if err != nil {
		if closed {
			return false, devices.DeviceFatal(driverName+": device is closed", nil)
		}
		return false, err
	}
	if closed {
		_ = c.Close()
		return false, devices.DeviceFatal(driverName+": device is closed", nil)
	}
	d.c = c
	c.heard = &d.heard
	c.noteHeard()
	return false, nil
}

// do runs one exchange with the cartridge. Set repeatable only for exchanges that change nothing: they are
// tried again on a fresh connection when an idle one turns out to have been lost.
func (d *Device) do(ctx context.Context, op string, repeatable bool, f func(c *client) error) error {
	if err := d.lock(ctx); err != nil {
		return err
	}
	defer d.unlock()

	return d.doLocked(ctx, op, repeatable, f)
}

func (d *Device) doLocked(ctx context.Context, op string, repeatable bool, f func(c *client) error) (err error) {
	d.requested.Store(time.Now().UnixNano())
	if d.IsClosed() {
		return devices.DeviceFatal(driverName+": device is closed", nil)
	}

	// a request given up while it waited its turn must not touch the connection: it would be closed for nothing.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return failed(op, ctxErr)
	}

	for attempt := 0; ; attempt++ {
		if d.IsClosed() {
			// closed while this request was running, which ended it: it must not connect again.
			d.drop()
			return devices.DeviceFatal(driverName+": device is closed", nil)
		}
		var reused bool
		reused, err = d.ensureConnected(ctx)
		if err != nil && d.IsClosed() {
			d.drop()
			return devices.DeviceFatal(driverName+": device is closed", nil)
		}
		if err == nil && reused && !repeatable && time.Since(d.lastUsed) >= idleProbeAfter {
			stop := d.c.watch(ctx)
			// the Link answers this at once, whatever else it does: only one that is gone stays silent.
			probeErr := d.c.syncWithin(replyTimeout)
			if !stop() || probeErr != nil {
				d.drop()
				if ctxErr := ctx.Err(); ctxErr != nil {
					return failed(op, ctxErr)
				}
				// nothing was sent for this request, so it can start again on a fresh connection:
				continue
			}
		}
		if err == nil {
			stop := d.c.watch(ctx)
			err = f(d.c)
			d.lastUsed = time.Now()
			if !stop() && err == nil {
				// ctx ended just as the exchange completed, so the connection is being closed:
				d.drop()
				return nil
			}
		}
		if err == nil {
			return nil
		}

		// after any failure the state of the connection is unknown:
		d.drop()

		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		} else if repeatable && reused && attempt == 0 && !isRefusal(err) && !isTimeout(err) {
			// a connection that sat idle may have been dropped by the Link. One that timed out is another
			// matter: the Link is likely gone, and trying again would only make the application wait longer.
			continue
		}

		return failed(op, err)
	}
}

// failed reports a failed exchange. It is never fatal: the device recovers by itself, on a fresh connection
// for the next request. A fatal error would make SNI close the device and forget it while other applications
// are still waiting to use it; those then fail too, and a request that was already running can leave a
// device behind whose connection is never closed, using up one of the few the Link accepts.
func failed(op string, err error) error {
	return devices.DeviceNonFatal(fmt.Sprintf("%s: %s: %s", driverName, op, describe(err)), err)
}

// describe words an error for people: the Link's reason when it refused, rather than the websocket status.
func describe(err error) string {
	var unchecked *uncheckedFileError
	if errors.As(err, &unchecked) {
		return "the file was sent, but could not be checked: " + describe(unchecked.err)
	}
	var closed wsutil.ClosedError
	if errors.As(err, &closed) && closed.Reason != "" {
		return "the link refused: " + closed.Reason
	}
	return err.Error()
}

// alive checks that the link still answers, without disturbing a request that is already running.
func (d *Device) alive(ctx context.Context) (name string, ok bool) {
	d.stateMu.Lock()
	name, closed := d.name, d.closed
	d.stateMu.Unlock()
	if closed {
		return "", false
	}

	select {
	case d.busy <- struct{}{}:
	default:
		// a request is running. Applications that poll keep one running nearly all the time, so it says the
		// link is there only if the link was heard from lately: one that was unplugged is merely silent.
		if time.Since(time.Unix(0, d.heard.Load())) < replyTimeout {
			return name, name != ""
		}
		return "", false
	}
	defer d.unlock()

	if d.c == nil {
		return "", false
	}
	stop := d.c.watch(ctx)
	defer stop()
	list, err := d.c.callWithin(replyTimeout, "DeviceList")
	if err != nil || len(list) == 0 {
		d.drop()
		return "", false
	}
	d.lastUsed = time.Now()
	return list[0], true
}

// usedWithin tells whether an application asked for something within the given time.
func (d *Device) usedWithin(within time.Duration) bool {
	at := d.requested.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < within
}

func (d *Device) IsClosed() bool {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	return d.closed
}

// Close releases the connection. A request in progress is ended, since the Link may not be answering it
// and whoever closes the device, such as SNI's menu when it disconnects everything, must not wait for that.
func (d *Device) Close() error {
	d.stateMu.Lock()
	d.closed = true
	live, cancelConnect := d.live, d.cancelConnect
	d.stateMu.Unlock()
	d.closingOnce.Do(func() { close(d.closing) })
	if live != nil {
		_ = live.Close()
	}
	if cancelConnect != nil {
		cancelConnect()
	}

	d.busy <- struct{}{}
	defer d.unlock()
	d.drop()
	return nil
}

// FetchFields implements devices.DeviceInfo.
func (d *Device) FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error) {
	var info []string
	err = d.do(ctx, "info", true, func(c *client) (err error) {
		info, err = c.call("Info")
		return
	})
	if err != nil {
		return nil, err
	}

	// Info replies [firmware version, "SD2SNES", running ROM, flags...]
	at := func(i int) string {
		if i < len(info) {
			return info[i]
		}
		return ""
	}

	d.stateMu.Lock()
	model := strings.TrimSpace(strings.TrimPrefix(d.name, "SD2SNES"))
	d.stateMu.Unlock()
	if model == "" {
		model = at(1)
	}

	values = make([]string, 0, len(fields))
	for _, field := range fields {
		switch field {
		case sni.Field_DeviceName:
			values = append(values, model)
		case sni.Field_DeviceVersion:
			values = append(values, at(0))
		case sni.Field_RomFileName:
			values = append(values, at(2))
		default:
			values = append(values, "")
		}
	}
	return values, nil
}

// command runs a command that has no reply and waits for the cartridge to accept it.
func (d *Device) command(ctx context.Context, opcode string, operands ...string) error {
	return d.do(ctx, opcode, false, func(c *client) error {
		if err := c.send(opcode, spaceSNES, operands...); err != nil {
			return err
		}
		return c.sync()
	})
}

func (d *Device) ResetSystem(ctx context.Context) error { return d.command(ctx, "Reset") }

func (d *Device) ResetToMenu(ctx context.Context) error { return d.command(ctx, "Menu") }

func (d *Device) PauseUnpause(context.Context, bool) (bool, error) {
	return false, devices.WithCode(codes.Unimplemented, errors.New(driverName+": pause is not supported"))
}

func (d *Device) PauseToggle(context.Context) error {
	return devices.WithCode(codes.Unimplemented, errors.New(driverName+": pause is not supported"))
}
