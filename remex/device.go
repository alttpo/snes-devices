package remex

// Device is the device side of Remex that drivers share: memory reads and
// writes, region sets and watches, the filesystem opcodes, and console control
// and device information, all through a Session. A driver supplies the port
// through a Link and embeds the Device in its own device type.
//
// A driver whose port also speaks a legacy protocol (the FXPAK's USB
// protocol) switches modes on demand:
//
//   - Device operations enter Remex through the Link when no session is active.
//   - A legacy command first ends the session with Leave, under the
//     operation lock (LockOp), so a mode switch never races another operation.
//
// Ending a session clears the device's region sets, watchers and auto-save
// override. The Device keeps its own record of those (see watch.go), restores
// them whenever it enters Remex, and re-enters straight after a legacy command
// when any are active. File and folder handles are not restored: a file
// operation that loses its session fails with Aborted.
//
// A driver whose port speaks only Remex (an emulator on TCP) leaves
// Options.KnownFeatures nil; then every request goes through Remex.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes/asm"
	"github.com/alttpo/snes/timing"
	"google.golang.org/grpc/codes"
)

// Timeouts bound how long the client waits on the device.
type Timeouts struct {
	// NoData is how long a request may go without the device sending
	// anything before the session is declared dead.
	NoData time.Duration
	// Write is how long a write may make no progress before the port is
	// abandoned.
	Write time.Duration
	// HonorCallerDeadline lets a caller's context end its wait. It never cuts
	// the device's I/O short: a response still comes and is discarded.
	HonorCallerDeadline bool
}

// DefaultTimeouts are used when Options.Timeouts is nil.
var DefaultTimeouts = Timeouts{NoData: 15 * time.Second, Write: 15 * time.Second, HonorCallerDeadline: true}

// Options configure a Session or Device.
type Options struct {
	// Name prefixes log lines and error messages, such as "fxpakpro".
	Name string
	// Port names the port in log lines, such as "COM4" or "127.0.0.1:24940".
	Port string
	// Timeouts returns the timeouts to use. It is called each time they are
	// needed, so a driver's settings apply as they change. nil means
	// DefaultTimeouts.
	Timeouts func() Timeouts
	// Debug, if set, receives a line for every frame and other detail.
	Debug *log.Logger
	// KnownFeatures is set by a driver whose port also speaks a legacy
	// protocol: it reports the hello features the device is known to have
	// (from an earlier session), if any. A request that has a legacy
	// equivalent (INFO, reset, return to menu, boot) enters Remex for itself
	// only when the features say the opcode is there; otherwise the request
	// reports that the driver should use its legacy command. nil means the
	// port speaks only Remex.
	KnownFeatures func() (features uint32, known bool)
}

func (o *Options) timeouts() Timeouts {
	if o.Timeouts == nil {
		return DefaultTimeouts
	}
	return o.Timeouts()
}

func (o *Options) name() string {
	if o.Name == "" {
		return "remex"
	}
	return o.Name
}

// Link is what a Device needs from the driver that owns its port.
type Link interface {
	// Enter starts a session on the port: usually Enter(port, withBreak,
	// opts, onEnd), with whatever the driver must do around it. It is called
	// with the operation lock held and no session active. onEnd must be
	// called once the session is over (Enter's onEnd does that).
	//
	// It returns nil and no error when Remex is not available and the legacy
	// protocol should be used. An error should be a devices.DeviceError;
	// anything else is reported as fatal.
	Enter(ctx context.Context, withBreak bool, onEnd func(err error)) (*Session, error)
	// IsClosed reports whether the port has been closed.
	IsClosed() bool
}

// Device is a Remex device. See the top of this file. Create one with
// NewDevice.
type Device struct {
	link Link
	opts Options

	// lock serializes client operations. See LockOp.
	lock ctxMutex

	// st is the Remex state. Guarded by lock.
	st state

	// reg holds the running WatchMemory streams and the region sets.
	reg registry

	// fsHandles are the file and folder handle IDs in use.
	fsHandles handlePool
}

// NewDevice returns a Device whose sessions come from link.
func NewDevice(link Link, opts Options) *Device {
	return &Device{link: link, opts: opts}
}

// Options returns the options the Device was made with.
func (d *Device) Options() Options { return d.opts }

func (d *Device) FatalError(cause error) devices.DeviceError {
	return devices.DeviceFatal(fmt.Sprintf("%s: %v", d.opts.name(), cause), cause)
}

func (d *Device) NonFatalError(cause error) devices.DeviceError {
	return devices.DeviceNonFatal(fmt.Sprintf("%s: %v", d.opts.name(), cause), cause)
}

// callerGaveUp builds the error returned to a caller whose context ended. It is
// non-fatal: the device itself is fine, so it must not be closed. It carries
// the matching gRPC code so the client sees DeadlineExceeded or Canceled
// rather than Unknown.
func (d *Device) callerGaveUp(op, when string, cause error) devices.DeviceError {
	return d.NonFatalError(CallerGaveUp(op, when, cause))
}

// CallerGaveUp wraps cause, a context's error, with its gRPC code.
func CallerGaveUp(op, when string, cause error) error {
	code := codes.Canceled
	if errors.Is(cause, context.DeadlineExceeded) {
		code = codes.DeadlineExceeded
	}
	return devices.WithCode(code, fmt.Errorf("%s: %s: %w", op, when, cause))
}

// ErrDeviceClosed fails the watches still running when the device closes.
var ErrDeviceClosed = errors.New("remex: device closed")

// Close ends every running watch with ErrDeviceClosed. The driver closes the
// port, which ends the session.
func (d *Device) Close() {
	d.reg.failAll(ErrDeviceClosed)
}

// Start enters Remex, as the health check of a device that speaks only Remex.
func (d *Device) Start() error {
	ctx, cancel := context.WithTimeout(context.Background(), d.opts.timeouts().NoData)
	defer cancel()
	return d.withSession(ctx, func(context.Context, *Session) error { return nil })
}

type lockedKeyType int

var lockedKey lockedKeyType

// LockOp takes the device for the duration of a client operation, unless ctx
// shows the caller already holds it (a composite operation issuing several
// requests). The returned context marks the lock as held; call the returned
// function to release it.
func (d *Device) LockOp(ctx context.Context, op string) (context.Context, func(), error) {
	if ctx.Value(lockedKey) != nil {
		return ctx, func() {}, nil
	}
	if err := d.lock.LockContext(ctx, d.opts.timeouts().HonorCallerDeadline); err != nil {
		return ctx, nil, d.callerGaveUp(op, "while waiting for the device", err)
	}
	return context.WithValue(ctx, lockedKey, &struct{}{}), d.unlockOp, nil
}

// unlockOp releases the lock at the end of a client operation. If a legacy
// command ended a session that had watches or an auto-save override, Remex is
// re-entered (in the background, as an operation of its own) so they carry on.
func (d *Device) unlockOp() {
	resume := d.st.resume
	d.st.resume = false
	d.lock.Unlock()
	if resume {
		go d.resume()
	}
}

// ctxMutex is a mutex whose Lock can give up when a context ends. The zero
// value is unlocked and ready to use.
type ctxMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *ctxMutex) sem() chan struct{} {
	m.once.Do(func() { m.ch = make(chan struct{}, 1) })
	return m.ch
}

// LockContext acquires the mutex, or returns ctx's error if the caller's
// deadline passes first (when honor is set; otherwise it waits regardless).
func (m *ctxMutex) LockContext(ctx context.Context, honor bool) error {
	sem := m.sem()
	if !honor {
		sem <- struct{}{}
		return nil
	}
	// An already-expired caller must not take the lock even when it is free;
	// select would otherwise pick between the two ready cases at random.
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ctxMutex) Unlock() {
	select {
	case <-m.sem():
	default:
		panic("remex: unlock of unlocked ctxMutex")
	}
}

// state is the Device's Remex state. All fields are guarded by d.lock.
type state struct {
	session *Session
	// cleanExit is set when the last session ended with an acknowledged $00,
	// so the port is known to be idle in legacy mode and the next entry can
	// skip BREAK.
	cleanExit bool
	// loggedHello limits the hello log line to the first session.
	loggedHello bool

	// autoSave is the auto-save override (an AutoSave mode) to restore in
	// each session, if autoSaveSet.
	autoSave    uint8
	autoSaveSet bool
	// resume is set when a legacy command ended a session that had state to
	// restore; the session is re-entered when the operation ends.
	resume bool

	// fsInfo is the filesystem info ($60) of session fsInfoSession.
	fsInfo        FSInfo
	fsInfoSession *Session
}

// HasSession reports whether a session is open. The caller must hold the lock.
func (d *Device) HasSession() bool { return d.st.session != nil }

// EnsureSession returns the active Remex session, entering Remex if needed. It
// returns nil and no error when Remex is not available and the legacy protocol
// should be used. The caller must hold the lock (see LockOp).
func (d *Device) EnsureSession(ctx context.Context) (*Session, error) {
	if s := d.st.session; s != nil {
		select {
		case <-s.Done():
			// ended underneath us. A failed session closes the port, which
			// the closed check below reports.
			d.st.session = nil
			d.st.cleanExit = errors.Is(s.Err(), ErrExited)
		default:
			return s, nil
		}
	}
	if d.link.IsClosed() {
		return nil, d.FatalError(fmt.Errorf("port is closed"))
	}

	s, err := d.link.Enter(ctx, !d.st.cleanExit, func(err error) {
		if !errors.Is(err, ErrExited) {
			d.reg.failAll(err)
		}
	})
	d.st.cleanExit = false
	if err != nil {
		var de devices.DeviceError
		if !errors.As(err, &de) {
			err = d.FatalError(err)
		}
		return nil, err
	}
	if s == nil {
		return nil, nil
	}

	d.st.session = s
	h := s.Hello()
	if !d.st.loggedHello {
		d.st.loggedHello = true
		log.Printf("%s: %s: Remex version %d, firmware $%08X, %d region sets, %d watchers, region pool %d, features $%08X\n",
			d.opts.name(), d.opts.Port, h.Version, h.FWVersion, h.MaxSets, h.MaxWatchers, h.RegionPool, h.Features)
	}
	s.SetEventHandler(d.reg.dispatch)
	if err = d.restore(ctx, s); err != nil {
		return nil, err
	}
	return s, nil
}

// Leave ends the active Remex session, if any, so the port is idle in legacy
// mode. The caller must hold the lock.
func (d *Device) Leave() error {
	s := d.st.session
	if s == nil {
		return nil
	}
	d.st.session = nil

	err := s.exit()
	d.st.cleanExit = err == nil
	if err != nil {
		return d.FatalError(fmt.Errorf("leaving Remex: %w", err))
	}
	if d.reg.active() || d.st.autoSaveSet {
		d.st.resume = true
	}
	return nil
}

// resume re-enters Remex after a legacy command ended a session that had
// region sets, watches or an auto-save override to restore.
func (d *Device) resume() {
	ctx, cancel := context.WithTimeout(context.Background(), d.opts.timeouts().NoData)
	defer cancel()
	ctx, unlock, err := d.LockOp(ctx, "remex resume")
	if err != nil {
		d.reg.failAll(err)
		return
	}
	defer unlock()
	if d.st.session != nil {
		return
	}
	if _, err = d.EnsureSession(ctx); err != nil {
		log.Printf("%s: %s: re-entering Remex: %v\n", d.opts.name(), d.opts.Port, err)
		d.reg.failAll(err)
	}
}

// requestError classifies an error from a Remex request: a status from the device is
// non-fatal, anything else means the session (and with it the port) is gone,
// and a caller giving up is reported as such.
func (d *Device) requestError(op string, err error) error {
	if err == nil {
		return nil
	}
	var se *StatusError
	var de devices.DeviceError
	switch {
	case errors.As(err, &de):
		// already classified
		return err
	case errors.As(err, &se):
		return d.NonFatalError(devices.WithCode(se.code(), fmt.Errorf("%s: %w", op, err)))
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return d.callerGaveUp(op, "waiting for the device", err)
	default:
		return d.FatalError(fmt.Errorf("%s: %w", op, err))
	}
}

// withSession runs fn with the device's Remex session, entering Remex if needed, and
// holds the device for the duration so no legacy command ends the session
// meanwhile. It fails if the firmware has no Remex. Note that the next legacy
// command (INFO, reset or boot on firmware without their Remex opcodes, or a
// file operation on a device without the filesystem opcodes) ends the session,
// and with it every region set, watcher and file handle.
func (d *Device) withSession(ctx context.Context, fn func(ctx context.Context, s *Session) error) error {
	ctx, unlock, err := d.LockOp(ctx, "remex")
	if err != nil {
		return err
	}
	defer unlock()

	s, err := d.EnsureSession(ctx)
	if err != nil {
		return err
	}
	if s == nil {
		return d.noSession()
	}
	return fn(ctx, s)
}

// pipelined is a pipelined request and where its response goes.
type pipelined struct {
	call    *pendingCall
	targets [][]byte // response bytes are copied into these in order
}

// awaitAll waits for every request in order and copies response data into the
// targets. It stops at the first failure; responses still to come are
// consumed and discarded by the session's reader.
func (d *Device) awaitAll(ctx context.Context, op string, pend []pipelined) error {
	for _, p := range pend {
		data, err := p.call.wait(ctx)
		if err != nil {
			return d.requestError(op, err)
		}
		for _, t := range p.targets {
			n := copy(t, data)
			data = data[n:]
		}
	}
	return nil
}

// ReadMemoryWith reads every request in mrsp through s, pipelined. The caller
// holds d.lock and has already filled in the device addresses.
func (d *Device) ReadMemoryWith(ctx context.Context, s *Session, mrsp []devices.MemoryReadResponse) error {
	var pend []pipelined
	var regions []Region
	var targets [][]byte

	flush := func() error {
		if len(regions) == 0 {
			return nil
		}
		c, err := s.startReadInline(regions)
		if err != nil {
			return err
		}
		pend = append(pend, pipelined{call: c, targets: targets})
		regions, targets = nil, nil
		return nil
	}

	for j := range mrsp {
		addr := mrsp[j].DeviceAddress.Address
		data := mrsp[j].Data

		if addr>>24 == 0x01 {
			// CMD space ($2A00-$2DFF), read in one request
			c, err := s.startReadCMD(uint16(addr), len(data))
			if err != nil {
				return d.requestError("read memory", err)
			}
			pend = append(pend, pipelined{call: c, targets: [][]byte{data}})
			continue
		}

		for off := 0; off < len(data); off += maxRegionSize {
			n := min(len(data)-off, maxRegionSize)
			regions = append(regions, Region{Addr: addr + uint32(off), Size: n})
			targets = append(targets, data[off:off+n])
			if len(regions) == maxInlineRegions {
				if err := flush(); err != nil {
					return d.requestError("read memory", err)
				}
			}
		}
	}
	if err := flush(); err != nil {
		return d.requestError("read memory", err)
	}

	return d.awaitAll(ctx, "read memory", pend)
}

// WriteMemoryWith writes through s, pipelined. WRAM writes go through the NMI
// exec hook, after all other writes, as on the legacy path.
func (d *Device) WriteMemoryWith(ctx context.Context, s *Session, mrsp []devices.MemoryWriteResponse, writes []devices.MemoryWriteRequest) error {
	var pend []pipelined
	var batch []RegionWrite
	var wramWrites []devices.MemoryWriteRequest

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		c, err := s.startWriteInline(batch)
		if err != nil {
			return err
		}
		pend = append(pend, pipelined{call: c})
		batch = nil
		return nil
	}

	for j, w := range writes {
		addr := mrsp[j].DeviceAddress.Address
		data := w.Data

		if addr >= 0xF50000 && addr < 0xF70000 {
			wramWrites = append(wramWrites, devices.MemoryWriteRequest{
				RequestAddress: mrsp[j].DeviceAddress,
				Data:           data,
			})
			continue
		}

		if addr>>24 == 0x01 {
			if len(data) == 0 {
				continue
			}
			c, err := s.startWriteCMD(uint16(addr), data)
			if err != nil {
				return d.requestError("write memory", err)
			}
			pend = append(pend, pipelined{call: c})
			continue
		}

		for off := 0; off < len(data); off += maxRegionSize {
			n := min(len(data)-off, maxRegionSize)
			batch = append(batch, RegionWrite{Addr: addr + uint32(off), Data: data[off : off+n]})
			if len(batch) == maxInlineRegions {
				if err := flush(); err != nil {
					return d.requestError("write memory", err)
				}
			}
		}
	}
	if err := flush(); err != nil {
		return d.requestError("write memory", err)
	}
	if err := d.awaitAll(ctx, "write memory", pend); err != nil {
		return err
	}

	// WRAM: install a copy routine as the NMI exec hook, which runs it once
	// and disarms itself by clearing $2C00 (see GenerateCopyAsm).
	for remaining := wramWrites; len(remaining) > 0; {
		code := [512]byte{}
		a := asm.NewEmitter(code[:], true)
		remaining = GenerateCopyAsm(a, remaining...)
		if d.opts.Debug != nil {
			a.WriteTextTo(d.opts.Debug.Writer())
		}
		if a.Len() > len(code) {
			return fmt.Errorf("too much WRAM data for the snescmd buffer; %d > %d", a.Len(), len(code))
		}

		awaitctx, cancel := context.WithTimeout(ctx, timing.Frame*60*5)
		err := d.awaitEXE(awaitctx, s, "pre-write")
		if err == nil {
			// One request: the device writes $2C00 last (section 9.2), so the
			// hook is armed only once the whole routine is in place.
			err = d.requestError("write WRAM", s.WriteCMD(awaitctx, cmdExe, code[:a.Len()]))
		}
		if err == nil {
			err = d.awaitEXE(awaitctx, s, "post-write")
		}
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// awaitEXE waits until $2C00 reads zero: no exec routine is armed, so a
// previous one has run (or none was installed).
func (d *Device) awaitEXE(ctx context.Context, s *Session, when string) error {
	for {
		b, err := s.ReadCMD(ctx, cmdExe, 1)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return d.NonFatalError(fmt.Errorf("could not acquire USB EXE %s: NMI exec hook did not run", when))
			}
			return d.requestError("write WRAM", err)
		}
		if len(b) == 1 && b[0] == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return d.NonFatalError(fmt.Errorf("could not acquire USB EXE %s: NMI exec hook did not run", when))
		case <-time.After(2 * time.Millisecond):
		}
	}
}
