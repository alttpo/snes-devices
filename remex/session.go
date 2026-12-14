// Package remex is a client for the Remex (Retro Memory Extensions) protocol,
// which the FXPAK Pro's firmware speaks on its USB serial port and emulators
// such as snes9x-remex speak on TCP.
//
// Session is the protocol client. Device builds the devices.Device
// operations on top of it, for drivers to embed; Link connects it to a port.
// The fxpakpro driver (USB, alongside the legacy protocol) and the remex
// driver (emulators on TCP) both use it.
package remex

// Client for the Remex (Retro Memory Extensions) protocol: the sd2snes firmware's
// src/REMEX.md is the specification, and section numbers below refer
// to it.
//
// Remex runs on the same CDC serial port as the legacy protocol. A session is
// entered with an escape block in legacy framing and ends with opcode $00, a
// CDC BREAK, or the port closing. Within a session the host may pipeline any
// number of requests; responses come back in request order, and watcher events
// arrive unprompted on an out-of-band channel.
//
// The device may block while sending if the host is not reading, so the spec
// requires the host to read continuously from a reader that does not depend on
// its writes completing (section 11). Session therefore runs one reader
// goroutine for the life of the session. It matches on-demand responses to
// requests in FIFO order and hands watcher events to the event handler.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
)

const (
	opExit       = 0x00
	opHello      = 0x01
	opAutoSave   = 0x02
	opSyncSRAM   = 0x03
	opInfo       = 0x04
	opReset      = 0x05
	opMenuReset  = 0x06
	opBoot       = 0x07
	opSetDefine  = 0x10
	opSetFree    = 0x11
	opSetClear   = 0x12
	opRead       = 0x20 // low nibble: 0 = stored set, 1-15 = inline region count
	opWrite      = 0x30 // low nibble: 0 = stored set, 1-15 = inline region count
	opWatchAdd   = 0x40
	opWatchDel   = 0x41
	opWatchClear = 0x42
	opCMDRead    = 0x50
	opCMDWrite   = 0x51
	opWatchEvent = 0xC0

	channelOOB = 0x80

	// legacy opcode that requests a switch to Remex (section 2.2)
	opLegacyEscape = 0x10
	// legacy response opcode, which a firmware without Remex answers the
	// escape with
	legacyOpResponse = 0x0F

	// most inline regions in one $2x/$3x request
	maxInlineRegions = 15
	// most bytes in one region
	maxRegionSize = 256
	// a frame's len field is a u16
	maxPayload = 0xFFFF

	// CMD space bounds as the SNES sees it (section 9)
	cmdStart = 0x2A00
	cmdEnd   = 0x2E00
	// first byte of the NMI exec hook; non-zero arms it (section 9.4)
	cmdExe = 0x2C00

	requestHeaderSize  = 4
	responseHeaderSize = 5
)

// how long entry waits for the hello frame after the escape block. The spec
// says about 1 s; the margin covers a busy host.
var helloTimeout = 1500 * time.Millisecond

// how long BREAK is held when entering Remex (section 2.2)
var breakDuration = 50 * time.Millisecond

// read timeout for each Read the session reader makes. It only bounds how
// promptly the reader notices silence; it is not itself a failure.
const readPoll = 100 * time.Millisecond

// Status is a Remex response status code (section 3.4).
type Status uint8

const (
	StatusOK           Status = 0x00
	StatusBadSeq       Status = 0x01
	StatusBadOpcode    Status = 0x02
	StatusBadLength    Status = 0x03
	StatusBadArgument  Status = 0x04
	StatusBadAddress   Status = 0x05
	StatusIDRange      Status = 0x06
	StatusIDInUse      Status = 0x07
	StatusIDNotFound   Status = 0x08
	StatusSetInUse     Status = 0x09
	StatusNoResources  Status = 0x0A
	StatusBusy         Status = 0x0B
	StatusNotAvailable Status = 0x0C
	StatusIOError      Status = 0x0D
	StatusBadPath      Status = 0x0E
	StatusDiskFull     Status = 0x0F
)

var statusNames = [...]string{
	"OK", "BAD_SEQ", "BAD_OPCODE", "BAD_LENGTH", "BAD_ARGUMENT", "BAD_ADDRESS",
	"ID_RANGE", "ID_IN_USE", "ID_NOT_FOUND", "SET_IN_USE", "NO_RESOURCES",
	"BUSY", "NOT_AVAILABLE", "IO_ERROR", "BAD_PATH", "DISK_FULL",
}

// code is the gRPC status code that best describes s.
func (s Status) code() codes.Code {
	switch s {
	case StatusBadArgument, StatusBadAddress, StatusBadLength:
		return codes.InvalidArgument
	case StatusIDRange, StatusNoResources:
		return codes.ResourceExhausted
	case StatusIDInUse, StatusSetInUse:
		return codes.AlreadyExists
	case StatusIDNotFound:
		return codes.NotFound
	case StatusBusy:
		return codes.Unavailable
	case StatusNotAvailable:
		return codes.FailedPrecondition
	case StatusIOError:
		return codes.DataLoss
	case StatusBadPath:
		return codes.InvalidArgument
	case StatusDiskFull:
		return codes.ResourceExhausted
	}
	return codes.Internal
}

// FRESULT values an IO_ERROR carries (section 10.2)
const (
	frDiskErr          = 1
	frIntErr           = 2
	frNotReady         = 3
	frNoFile           = 4
	frNoPath           = 5
	frInvalidName      = 6
	frDenied           = 7
	frExist            = 8
	frInvalidObject    = 9
	frWriteProtected   = 10
	frNoFilesystem     = 13
	frLocked           = 16
	frTooManyOpenFiles = 18
)

var frNames = map[uint8]string{
	frDiskErr: "FR_DISK_ERR", frIntErr: "FR_INT_ERR", frNotReady: "FR_NOT_READY",
	frNoFile: "FR_NO_FILE", frNoPath: "FR_NO_PATH", frInvalidName: "FR_INVALID_NAME",
	frDenied: "FR_DENIED", frExist: "FR_EXIST", frInvalidObject: "FR_INVALID_OBJECT",
	frWriteProtected: "FR_WRITE_PROTECTED", frNoFilesystem: "FR_NO_FILESYSTEM",
	frLocked: "FR_LOCKED", frTooManyOpenFiles: "FR_TOO_MANY_OPEN_FILES",
}

// frCode is the gRPC status code for an IO_ERROR's FRESULT.
func frCode(fr uint8) codes.Code {
	switch fr {
	case frNoFile, frNoPath:
		return codes.NotFound
	case frExist:
		return codes.AlreadyExists
	case frDenied, frLocked, frWriteProtected, frNoFilesystem:
		return codes.FailedPrecondition
	case frInvalidName:
		return codes.InvalidArgument
	case frNotReady:
		return codes.Unavailable
	case frInvalidObject:
		return codes.Aborted
	case frTooManyOpenFiles:
		return codes.ResourceExhausted
	}
	return codes.DataLoss
}

func (s Status) String() string {
	if int(s) < len(statusNames) {
		return statusNames[s]
	}
	return fmt.Sprintf("status $%02X", uint8(s))
}

// StatusError is a request the device answered with a status other than OK.
// The session is still usable afterwards.
type StatusError struct {
	Op      uint8
	Status  Status
	Payload []byte
}

// FRESULT is the FatFs result an IO_ERROR carries, or 0.
func (e *StatusError) FRESULT() uint8 {
	if e.Status == StatusIOError && len(e.Payload) >= 1 {
		return e.Payload[0]
	}
	return 0
}

// code is the gRPC status code that best describes e.
func (e *StatusError) code() codes.Code {
	if fr := e.FRESULT(); fr != 0 {
		return frCode(fr)
	}
	return e.Status.code()
}

func (e *StatusError) Error() string {
	switch {
	case e.Status == StatusIOError && len(e.Payload) >= 1:
		if name, ok := frNames[e.Payload[0]]; ok {
			return fmt.Sprintf("remex: op $%02X: %v (%s)", e.Op, e.Status, name)
		}
		return fmt.Sprintf("remex: op $%02X: %v (FRESULT %d)", e.Op, e.Status, e.Payload[0])
	case e.Status == StatusDiskFull && len(e.Payload) >= 2:
		return fmt.Sprintf("remex: op $%02X: %v (%d bytes written)", e.Op, e.Status, binary.LittleEndian.Uint16(e.Payload))
	case e.Status == StatusBadSeq && len(e.Payload) >= 1:
		return fmt.Sprintf("remex: op $%02X: %v (expected seq $%02X)", e.Op, e.Status, e.Payload[0])
	}
	return fmt.Sprintf("remex: op $%02X: %v", e.Op, e.Status)
}

var (
	// ErrUnsupported means the firmware has no Remex: it rejected the escape
	// opcode, or the port cannot send BREAK. The port is still in step for the
	// legacy protocol.
	ErrUnsupported = errors.New("remex: firmware does not support Remex")
	// ErrNoHello means nothing recognizable came back after the escape
	// block. The legacy stream state is unknown; the spec says to close and
	// reopen the port before using legacy.
	ErrNoHello = errors.New("remex: no hello frame after the escape block")
	// ErrExited is the error left on a session that ended with a clean $00.
	ErrExited = errors.New("remex: session has ended")
)

// Hello is the hello payload (section 5).
type Hello struct {
	Nonce       uint32
	Version     uint8
	MaxSets     uint8
	MaxWatchers uint8
	// State bit 0: auto-save currently enabled; bit 1: auto-save override active.
	State      uint8
	RegionPool uint16
	FWVersion  uint32
	// Features are the optional opcode groups the device supports; 0 from
	// firmware that predates the field.
	Features uint32
}

// hello features bits (section 5)
const (
	FeatureFilesystem = 1 << 0
	FeatureInfo       = 1 << 1 // $04
	FeatureReset      = 1 << 2 // $05
	FeatureMenuReset  = 1 << 3 // $06
	FeatureBoot       = 1 << 4 // $07
)

// HasFilesystem reports whether the device offers the filesystem opcodes.
func (h Hello) HasFilesystem() bool { return h.Features&FeatureFilesystem != 0 }

// has reports whether the device offers every feature in mask.
func (h Hello) has(mask uint32) bool { return h.Features&mask == mask }

func ParseHello(p []byte) (h Hello, err error) {
	if len(p) < 16 {
		return h, fmt.Errorf("remex: hello payload is %d bytes; want at least 16", len(p))
	}
	h.Nonce = binary.LittleEndian.Uint32(p[0:4])
	h.Version = p[4]
	h.MaxSets = p[5]
	h.MaxWatchers = p[6]
	h.State = p[7]
	h.RegionPool = binary.LittleEndian.Uint16(p[8:10])
	h.FWVersion = binary.LittleEndian.Uint32(p[10:14])
	if len(p) >= 20 {
		h.Features = binary.LittleEndian.Uint32(p[16:20])
	}
	return
}

// Region is a FXPAK address range of 1 to 256 bytes.
type Region struct {
	Addr uint32
	Size int
}

func (r Region) validate() error {
	if r.Size < 1 || r.Size > maxRegionSize {
		return fmt.Errorf("remex: region $%06X size %d is not between 1 and %d", r.Addr, r.Size, maxRegionSize)
	}
	if r.Addr > 0xFFFFFF || r.Addr+uint32(r.Size)-1 > 0xFFFFFF {
		return fmt.Errorf("remex: region $%06X+%d extends past $FFFFFF", r.Addr, r.Size)
	}
	return nil
}

func (r Region) appendTo(b []byte) []byte {
	return append(b, byte(r.Addr), byte(r.Addr>>8), byte(r.Addr>>16), byte(r.Size))
}

// RegionWrite is data to write at a FXPAK address, 1 to 256 bytes.
type RegionWrite struct {
	Addr uint32
	Data []byte
}

// Event is a watcher event (section 8.5).
type Event struct {
	WatcherID uint8
	// B is the counter value that triggered the read.
	B uint8
	// Skipped counts fires skipped since this watcher's previous event because
	// the host was not reading fast enough (at most 255).
	Skipped uint8
	// Data is the region set's bytes, in set order.
	Data []byte
}

// pendingCall is one request awaiting its on-demand response.
type pendingCall struct {
	honor  bool // HonorCallerDeadline
	op     uint8
	seq    uint8
	sentAt time.Time

	done    chan struct{}
	status  Status
	payload []byte
	err     error
}

func (c *pendingCall) complete(status Status, payload []byte, err error) {
	c.status, c.payload, c.err = status, payload, err
	close(c.done)
}

// result reports the response, once c.done is closed.
func (c *pendingCall) result() ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.status != StatusOK {
		return c.payload, &StatusError{Op: c.op, Status: c.status, Payload: c.payload}
	}
	return c.payload, nil
}

// wait blocks until the response arrives, or the caller's context ends (if
// Timeouts.HonorCallerDeadline). A caller giving up does not disturb the session: the
// reader still consumes the response when it comes and discards it.
func (c *pendingCall) wait(ctx context.Context) ([]byte, error) {
	var cancelled <-chan struct{}
	if c.honor && ctx != nil {
		cancelled = ctx.Done()
	}
	select {
	case <-c.done:
		return c.result()
	case <-cancelled:
		select {
		case <-c.done:
			return c.result()
		default:
		}
		return nil, ctx.Err()
	}
}

// Session is an active Remex session on a port. Its methods are safe for
// concurrent use; requests from concurrent callers are pipelined.
type Session struct {
	port  Port
	opts  Options
	hello Hello

	// wmu serializes frame writes, so seq numbers go out in order.
	wmu sync.Mutex
	seq uint8 // next request seq; guarded by wmu

	mu       sync.Mutex
	pending  []*pendingCall // requests awaiting responses, in send order
	err      error          // why the session ended; nil while it is live
	exiting  bool           // $00 has been sent
	onEvent  func(Event)
	lastRead time.Time // when the reader last received any byte

	// rbuf holds bytes read past the hello frame during entry.
	rbuf []byte
	// done is closed once the reader goroutine has stopped touching the port.
	done chan struct{}
	// onEnd runs once, after the reader has stopped.
	onEnd func(err error)
}

// Enter switches a port that is idle in legacy mode to Remex (section 2.2)
// and starts the session's reader. onEnd is called once the session is over and
// its reader no longer touches the port.
//
// withBreak sends a CDC BREAK first, which resets all of the device's USB
// state. It can be skipped when the port is known to be idle in legacy mode
// with nothing in flight, such as straight after a clean $00 exit.
//
// opts.Name, Timeouts and Debug apply.
func Enter(port Port, withBreak bool, opts Options, onEnd func(err error)) (s *Session, err error) {
	if withBreak {
		if err = port.ResetOutputBuffer(); err != nil {
			log.Printf("%s: remex: ResetOutputBuffer: %v\n", opts.name(), err)
		}
		if err = port.Break(breakDuration); err != nil {
			// Linux's cdc-acm refuses BREAK unless the device advertises it,
			// which Remex firmware does (section 2.1).
			return nil, fmt.Errorf("%w: BREAK failed: %v", ErrUnsupported, err)
		}
		if err = port.ResetInputBuffer(); err != nil {
			log.Printf("%s: remex: ResetInputBuffer: %v\n", opts.name(), err)
		}
	}

	esc, nonce := escapeBlock()
	if _, err = writeWithTimeout(port, esc, opts.timeouts().Write, opts.name()); err != nil {
		return nil, fmt.Errorf("remex: sending escape block: %w", err)
	}

	hello, rest, err := awaitHello(port, nonce)
	if err != nil {
		return nil, err
	}

	s = &Session{
		port:     port,
		opts:     opts,
		hello:    hello,
		rbuf:     rest,
		done:     make(chan struct{}),
		onEnd:    onEnd,
		lastRead: time.Now(),
	}
	go s.readLoop()
	return s, nil
}

// escapeBlock is the legacy-framed block that requests a switch to Remex
// (section 2.2), with a fresh nonce.
func escapeBlock() (esc []byte, nonce [4]byte) {
	_, _ = rand.Read(nonce[:])
	esc = make([]byte, 512)
	copy(esc, "USBA")
	esc[4] = opLegacyEscape
	esc[7] = 1 // requested protocol version
	copy(esc[8:12], nonce[:])
	return
}

// Probe enters Remex on a connection that is otherwise unused, such as a
// fresh TCP connection to an emulator, long enough to read the hello, and
// returns it. The caller should set a deadline on the connection first and
// close it afterwards. A device that is busy with another host may never
// answer; ok reports whether the hello came.
func Probe(rw io.ReadWriter) (h Hello, ok bool) {
	esc, nonce := escapeBlock()
	if _, err := rw.Write(esc); err != nil {
		return h, false
	}
	var hdr [responseHeaderSize]byte
	if _, err := io.ReadFull(rw, hdr[:]); err != nil || hdr[0] != opHello || hdr[1] != 0xFF {
		return h, false
	}
	p := make([]byte, binary.LittleEndian.Uint16(hdr[3:]))
	if _, err := io.ReadFull(rw, p); err != nil {
		return h, false
	}
	h, err := ParseHello(p)
	if err != nil || h.Nonce != binary.LittleEndian.Uint32(nonce[:]) {
		return h, false
	}
	return h, true
}

// awaitHello reads and discards bytes until the hello frame with our nonce
// arrives, and returns any bytes read past it.
func awaitHello(port Port, nonce [4]byte) (h Hello, rest []byte, err error) {
	if err = port.SetReadTimeout(readPoll); err != nil {
		return h, nil, fmt.Errorf("remex: SetReadTimeout: %w", err)
	}

	deadline := time.Now().Add(helloTimeout)
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 512)
	for {
		// hello: op $01, seq $FF, status $00, len u16 >= 16, payload starting with the nonce
		for i := 0; i+responseHeaderSize+4 <= len(buf); i++ {
			if buf[i] != opHello || buf[i+1] != 0xFF || buf[i+2] != 0 {
				continue
			}
			n := int(binary.LittleEndian.Uint16(buf[i+3:]))
			if n < 16 || !bytes.Equal(buf[i+5:i+9], nonce[:]) {
				continue
			}
			end := i + responseHeaderSize + n
			for len(buf) < end {
				if time.Now().After(deadline) {
					return h, nil, ErrNoHello
				}
				var k int
				k, err = port.Read(tmp)
				if err != nil {
					return h, nil, fmt.Errorf("remex: reading hello: %w", err)
				}
				buf = append(buf, tmp[:k]...)
			}
			h, err = ParseHello(buf[i+responseHeaderSize : end])
			return h, append([]byte(nil), buf[end:]...), err
		}

		// A legacy response block means the firmware rejected opcode $10:
		// 'USBA', byte 4 = $0F (response), byte 5 != 0 (error).
		if i := bytes.Index(buf, []byte("USBA")); i >= 0 && len(buf) >= i+6 &&
			buf[i+4] == legacyOpResponse && buf[i+5] != 0 {
			// Consume the rest of the 512-byte block so the legacy stream stays
			// in step for whatever comes next.
			for len(buf)-i < 512 && time.Now().Before(deadline) {
				k, rerr := port.Read(tmp)
				if rerr != nil {
					break
				}
				buf = append(buf, tmp[:k]...)
			}
			return h, nil, fmt.Errorf("%w: escape rejected with legacy error %d", ErrUnsupported, buf[i+5])
		}

		if time.Now().After(deadline) {
			return h, nil, ErrNoHello
		}
		var k int
		k, err = port.Read(tmp)
		if err != nil {
			return h, nil, fmt.Errorf("remex: reading hello: %w", err)
		}
		buf = append(buf, tmp[:k]...)
		// keep the scan window bounded; nothing we look for is longer than a
		// legacy block
		if len(buf) > 4096 {
			buf = append(buf[:0], buf[len(buf)-1024:]...)
		}
	}
}

// Hello returns the hello payload the device sent when the session started.
func (s *Session) Hello() Hello { return s.hello }

// Err reports why the session ended, or nil while it is live.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Done is closed once the session has ended and its reader has stopped.
func (s *Session) Done() <-chan struct{} { return s.done }

// SetEventHandler sets the function that receives watcher events. It runs on
// the session's reader goroutine, which must keep reading for the device to
// make progress, so it must return quickly; hand the event off if there is real
// work to do. Event data is owned by the handler.
func (s *Session) SetEventHandler(f func(Event)) {
	s.mu.Lock()
	s.onEvent = f
	s.mu.Unlock()
}

// fail ends the session with err, unless it has already ended, and fails every
// request still awaiting a response.
func (s *Session) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	calls := s.pending
	s.pending = nil
	err = s.err
	s.mu.Unlock()

	for _, c := range calls {
		c.complete(0, nil, err)
	}
}

// start sends one request and returns without waiting for its response.
// Payload parts are concatenated.
func (s *Session) start(op uint8, payload ...[]byte) (*pendingCall, error) {
	n := 0
	for _, p := range payload {
		n += len(p)
	}
	if n > maxPayload {
		return nil, fmt.Errorf("remex: op $%02X payload of %d bytes exceeds %d", op, n, maxPayload)
	}

	frame := make([]byte, requestHeaderSize, requestHeaderSize+n)
	for _, p := range payload {
		frame = append(frame, p...)
	}

	s.wmu.Lock()
	defer s.wmu.Unlock()

	c := &pendingCall{honor: s.opts.timeouts().HonorCallerDeadline, op: op, seq: s.seq, done: make(chan struct{}), sentAt: time.Now()}
	frame[0] = op
	frame[1] = c.seq
	binary.LittleEndian.PutUint16(frame[2:], uint16(n))

	// Register before writing, so the reader can match the response however
	// quickly it comes.
	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return nil, err
	}
	if s.exiting {
		s.mu.Unlock()
		return nil, ErrExited
	}
	if op == opExit {
		s.exiting = true
	}
	s.pending = append(s.pending, c)
	s.mu.Unlock()

	s.seq++

	if s.opts.Debug != nil {
		s.opts.Debug.Printf("remex: -> op=$%02X seq=$%02X len=%d\n", op, c.seq, n)
	}
	if _, err := writeWithTimeout(s.port, frame, s.opts.timeouts().Write, s.opts.name()); err != nil {
		// The device may have taken part of the frame, so the stream is out
		// of step. Close the port so the reader stops too; a DTR drop resets
		// the device's USB state.
		err = fmt.Errorf("remex: writing op $%02X: %w", op, err)
		s.fail(err)
		abandonPort(s.port, s.opts.name())
		return nil, err
	}
	return c, nil
}

// call sends one request and waits for its response.
func (s *Session) call(ctx context.Context, op uint8, payload ...[]byte) ([]byte, error) {
	c, err := s.start(op, payload...)
	if err != nil {
		return nil, err
	}
	return c.wait(ctx)
}

// readLoop reads frames until the session ends.
func (s *Session) readLoop() {
	err := s.readFrames()
	if errors.Is(err, ErrExited) {
		if s.opts.Debug != nil {
			s.opts.Debug.Printf("remex: session exited\n")
		}
	} else {
		log.Printf("%s: remex: session ended: %v\n", s.opts.name(), err)
		// The stream is out of step or the device is unresponsive. Closing
		// the port drops DTR, which resets the device's USB state, and lets
		// SNI reopen the device.
		abandonPort(s.port, s.opts.name())
	}
	s.fail(err)
	close(s.done)
	if s.onEnd != nil {
		s.onEnd(err)
	}
}

func (s *Session) readFrames() error {
	if err := s.port.SetReadTimeout(readPoll); err != nil {
		return fmt.Errorf("remex: SetReadTimeout: %w", err)
	}

	var hdr [responseHeaderSize]byte
	oobSeq := uint8(0)
	for {
		if err := s.readFull(hdr[:]); err != nil {
			return err
		}
		op, seq, status := hdr[0], hdr[1], Status(hdr[2])
		payload := make([]byte, binary.LittleEndian.Uint16(hdr[3:]))
		if err := s.readFull(payload); err != nil {
			return err
		}
		if s.opts.Debug != nil {
			s.opts.Debug.Printf("remex: <- op=$%02X seq=$%02X status=%v len=%d\n", op, seq, status, len(payload))
		}

		if op&channelOOB != 0 {
			// out-of-band: seq counts every out-of-band frame, and a gap
			// means lost data (section 10)
			if seq != oobSeq {
				return fmt.Errorf("remex: out-of-band seq $%02X; expected $%02X", seq, oobSeq)
			}
			oobSeq++
			if op == opWatchEvent && status == StatusOK && len(payload) >= 3 {
				s.mu.Lock()
				f := s.onEvent
				s.mu.Unlock()
				if f != nil {
					f(Event{WatcherID: payload[0], B: payload[1], Skipped: payload[2], Data: payload[3:]})
				}
			}
			// any other out-of-band op is from a later protocol version: skip it
			continue
		}

		s.mu.Lock()
		if len(s.pending) == 0 {
			s.mu.Unlock()
			return fmt.Errorf("remex: unsolicited response op=$%02X seq=$%02X", op, seq)
		}
		c := s.pending[0]
		if c.op&0x7F != op || c.seq != seq {
			s.mu.Unlock()
			return fmt.Errorf("remex: response op=$%02X seq=$%02X; expected op=$%02X seq=$%02X",
				op, seq, c.op&0x7F, c.seq)
		}
		s.pending = s.pending[1:]
		exited := op == opExit && status == StatusOK
		if exited {
			// set before the caller hears about it, so anything it does next
			// sees the session as over
			s.err = ErrExited
		}
		s.mu.Unlock()

		c.complete(status, payload, nil)

		if status == StatusBadSeq {
			// we always send consecutive seqs, so the stream is out of step
			return fmt.Errorf("remex: device reported BAD_SEQ for op $%02X seq $%02X", op, seq)
		}
		if exited {
			return ErrExited
		}
	}
}

// readFull fills b from the port. Silence is only an error while a request is
// waiting: with nothing outstanding, the device sends only watcher events,
// which may legitimately be far apart.
func (s *Session) readFull(b []byte) error {
	for len(b) > 0 {
		if len(s.rbuf) > 0 {
			k := copy(b, s.rbuf)
			s.rbuf = s.rbuf[k:]
			b = b[k:]
			continue
		}

		n, err := s.port.Read(b)
		if n > 0 {
			b = b[n:]
			s.mu.Lock()
			s.lastRead = time.Now()
			s.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, io.EOF) && n > 0 {
				continue
			}
			return fmt.Errorf("remex: read: %w", err)
		}
		if n == 0 {
			if silent := s.silentFor(); silent >= s.opts.timeouts().NoData {
				return fmt.Errorf("remex: no data from device for %v with a request outstanding", silent)
			}
		}
	}
	return nil
}

// silentFor reports how long the oldest outstanding request has gone without
// the device sending anything, or 0 if nothing is outstanding.
func (s *Session) silentFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return 0
	}
	since := s.lastRead
	if t := s.pending[0].sentAt; t.After(since) {
		since = t
	}
	return time.Since(since)
}

// exit ends the session with $00 (section 2.3) and waits until the reader has
// stopped, so the port is idle in legacy mode. It does not give up when a
// caller's context ends: leaving partway would leave the stream out of step.
func (s *Session) exit() error {
	c, err := s.start(opExit)
	if err == nil {
		_, err = c.wait(nil)
	}
	<-s.done
	if err != nil {
		return err
	}
	if e := s.Err(); !errors.Is(e, ErrExited) {
		return e
	}
	return nil
}

// --- requests ---

// HelloRequest sends $01 and returns the device's limits and state.
func (s *Session) HelloRequest(ctx context.Context) (Hello, error) {
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	p, err := s.call(ctx, opHello, nonce[:])
	if err != nil {
		return Hello{}, err
	}
	h, err := ParseHello(p)
	if err == nil && !bytes.Equal(p[:4], nonce[:]) {
		err = fmt.Errorf("remex: hello echoed the wrong nonce")
	}
	return h, err
}

// RemexAutoSave modes for SetAutoSave.
const (
	AutoSaveDisable = 0
	AutoSaveEnable  = 1
	AutoSaveConfig  = 2 // clear the override; follow the config file
)

// SetAutoSave overrides SRAM auto-save for the session (section 7.1) and
// returns the new state, as in Hello.State.
func (s *Session) SetAutoSave(ctx context.Context, mode uint8) (state uint8, err error) {
	p, err := s.call(ctx, opAutoSave, []byte{mode})
	if err != nil {
		return 0, err
	}
	if len(p) < 1 {
		return 0, fmt.Errorf("remex: auto-save response is empty")
	}
	return p[0], nil
}

// SyncSRAM writes the game's SRAM to its .srm file now (section 7.2).
func (s *Session) SyncSRAM(ctx context.Context) error {
	_, err := s.call(ctx, opSyncSRAM)
	return err
}

// DefineSet stores a region set under id and returns its total size (section 6.1).
func (s *Session) DefineSet(ctx context.Context, id uint8, regions []Region) (total int, err error) {
	if len(regions) < 1 || len(regions) > 255 {
		return 0, fmt.Errorf("remex: a region set needs 1 to 255 regions, not %d", len(regions))
	}
	p := make([]byte, 0, 2+4*len(regions))
	p = append(p, id, byte(len(regions)))
	for _, r := range regions {
		if err = r.validate(); err != nil {
			return 0, err
		}
		p = r.appendTo(p)
	}
	rsp, err := s.call(ctx, opSetDefine, p)
	if err != nil {
		return 0, err
	}
	if len(rsp) < 2 {
		return 0, fmt.Errorf("remex: define set response is %d bytes; want 2", len(rsp))
	}
	return int(binary.LittleEndian.Uint16(rsp)), nil
}

// FreeSet frees region set id (section 6.2).
func (s *Session) FreeSet(ctx context.Context, id uint8) error {
	_, err := s.call(ctx, opSetFree, []byte{id})
	return err
}

// ClearSets frees every region set (section 6.3).
func (s *Session) ClearSets(ctx context.Context) error {
	_, err := s.call(ctx, opSetClear)
	return err
}

// ReadSet reads region set id (section 6.4).
func (s *Session) ReadSet(ctx context.Context, id uint8) ([]byte, error) {
	return s.call(ctx, opRead, []byte{id})
}

// startReadInline sends a read of 1 to 15 inline regions (section 6.5).
func (s *Session) startReadInline(regions []Region) (*pendingCall, error) {
	if len(regions) < 1 || len(regions) > maxInlineRegions {
		return nil, fmt.Errorf("remex: an inline read takes 1 to %d regions, not %d", maxInlineRegions, len(regions))
	}
	p := make([]byte, 0, 4*len(regions))
	for _, r := range regions {
		if err := r.validate(); err != nil {
			return nil, err
		}
		p = r.appendTo(p)
	}
	return s.start(opRead|uint8(len(regions)), p)
}

// ReadInline reads 1 to 15 regions and returns their bytes concatenated
// (section 6.5).
func (s *Session) ReadInline(ctx context.Context, regions ...Region) ([]byte, error) {
	c, err := s.startReadInline(regions)
	if err != nil {
		return nil, err
	}
	return c.wait(ctx)
}

// WriteSet writes data, exactly the set's total size, to region set id
// (section 6.6).
func (s *Session) WriteSet(ctx context.Context, id uint8, data []byte) error {
	_, err := s.call(ctx, opWrite, []byte{id}, data)
	return err
}

// startWriteInline sends a write of 1 to 15 inline regions (section 6.7).
func (s *Session) startWriteInline(writes []RegionWrite) (*pendingCall, error) {
	if len(writes) < 1 || len(writes) > maxInlineRegions {
		return nil, fmt.Errorf("remex: an inline write takes 1 to %d regions, not %d", maxInlineRegions, len(writes))
	}
	n := 0
	for _, w := range writes {
		n += 4 + len(w.Data)
	}
	p := make([]byte, 0, n)
	for _, w := range writes {
		r := Region{Addr: w.Addr, Size: len(w.Data)}
		if err := r.validate(); err != nil {
			return nil, err
		}
		p = append(r.appendTo(p), w.Data...)
	}
	return s.start(opWrite|uint8(len(writes)), p)
}

// WriteInline writes 1 to 15 regions (section 6.7). If the device rejects the
// request, regions before the bad one may already have been written.
func (s *Session) WriteInline(ctx context.Context, writes ...RegionWrite) error {
	c, err := s.startWriteInline(writes)
	if err != nil {
		return err
	}
	_, err = c.wait(ctx)
	return err
}

// RegisterWatcher registers watcher wid (section 8.1). It reads byte bAddr and
// fires when (b & (2^k-1)) == n, sending region set `set` as an event.
func (s *Session) RegisterWatcher(ctx context.Context, wid uint8, bAddr uint32, k, n, set uint8) error {
	if bAddr > 0xFFFFFF {
		return fmt.Errorf("remex: watcher address $%X is past $FFFFFF", bAddr)
	}
	_, err := s.call(ctx, opWatchAdd,
		[]byte{wid, byte(bAddr), byte(bAddr >> 8), byte(bAddr >> 16), k, n, set})
	return err
}

// UnregisterWatcher removes watcher wid (section 8.2).
func (s *Session) UnregisterWatcher(ctx context.Context, wid uint8) error {
	_, err := s.call(ctx, opWatchDel, []byte{wid})
	return err
}

// ClearWatchers removes every watcher (section 8.3).
func (s *Session) ClearWatchers(ctx context.Context) error {
	_, err := s.call(ctx, opWatchClear)
	return err
}

func (s *Session) startReadCMD(addr uint16, size int) (*pendingCall, error) {
	if size < 1 || size > cmdEnd-cmdStart {
		return nil, fmt.Errorf("remex: CMD read size %d is not between 1 and %d", size, cmdEnd-cmdStart)
	}
	return s.start(opCMDRead, []byte{byte(addr), byte(addr >> 8), byte(size), byte(size >> 8)})
}

// ReadCMD reads size bytes of CMD space from SNES address addr
// ($2A00-$2DFF) (section 9.1).
func (s *Session) ReadCMD(ctx context.Context, addr uint16, size int) ([]byte, error) {
	c, err := s.startReadCMD(addr, size)
	if err != nil {
		return nil, err
	}
	return c.wait(ctx)
}

func (s *Session) startWriteCMD(addr uint16, data []byte) (*pendingCall, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("remex: CMD write needs at least 1 byte")
	}
	return s.start(opCMDWrite, []byte{byte(addr), byte(addr >> 8)}, data)
}

// WriteCMD writes data to CMD space at SNES address addr (section 9.2). If the
// range includes $2C00, the device writes that byte last, so a complete NMI
// exec routine can be installed in one request.
func (s *Session) WriteCMD(ctx context.Context, addr uint16, data []byte) error {
	c, err := s.startWriteCMD(addr, data)
	if err != nil {
		return err
	}
	_, err = c.wait(ctx)
	return err
}

// DeviceInfo is the $04 device information (section 15.1).
type DeviceInfo struct {
	FWVersion    uint32
	FPGAFeatures uint16
	Config       uint16 // bit 0: in-game hook enabled; bit 1: in-game savestates enabled
	// State bit 0: a game is running (clear in the menu); bit 1: it uses MSU-1.
	State   uint8
	Version string
	Name    string
	// ROM is the path of the ROM file loaded last, the menu's own file while
	// the menu runs.
	ROM string
}

// GameRunning reports whether a game runs, rather than the menu.
func (i DeviceInfo) GameRunning() bool { return i.State&1 != 0 }

func parseDeviceInfo(p []byte) (i DeviceInfo, err error) {
	bad := func() (DeviceInfo, error) {
		return DeviceInfo{}, fmt.Errorf("remex: device information of %d bytes is cut short", len(p))
	}
	if len(p) < 11 {
		return bad()
	}
	i.FWVersion = binary.LittleEndian.Uint32(p[0:4])
	i.FPGAFeatures = binary.LittleEndian.Uint16(p[4:6])
	i.Config = binary.LittleEndian.Uint16(p[6:8])
	i.State = p[8]
	rest := p[10:]
	str := func(n int) (string, bool) {
		if len(rest) < n {
			return "", false
		}
		v := string(rest[:n])
		rest = rest[n:]
		return v, true
	}
	var ok bool
	if i.Version, ok = str(1 + int(rest[0])); !ok {
		return bad()
	}
	i.Version = i.Version[1:]
	if len(rest) < 1 {
		return bad()
	}
	if i.Name, ok = str(1 + int(rest[0])); !ok {
		return bad()
	}
	i.Name = i.Name[1:]
	if len(rest) < 2 {
		return bad()
	}
	n := int(binary.LittleEndian.Uint16(rest))
	rest = rest[2:]
	if i.ROM, ok = str(n); !ok {
		return bad()
	}
	return i, nil
}

// DeviceInfo reads the device information ($04, section 15.1).
func (s *Session) DeviceInfo(ctx context.Context) (DeviceInfo, error) {
	p, err := s.call(ctx, opInfo)
	if err != nil {
		return DeviceInfo{}, err
	}
	return parseDeviceInfo(p)
}

// ResetSNES resets the SNES ($05, section 15.2).
func (s *Session) ResetSNES(ctx context.Context) error {
	_, err := s.call(ctx, opReset)
	return err
}

// ResetToMenu returns to the menu ($06, section 15.3).
func (s *Session) ResetToMenu(ctx context.Context) error {
	_, err := s.call(ctx, opMenuReset)
	return err
}

// bootPayload is a $07 request's payload: flags 0, then the path.
func bootPayload(path string) ([]byte, error) {
	if len(path) > 0xFFFF {
		return nil, fmt.Errorf("remex: path of %d bytes is too long", len(path))
	}
	b := []byte{0}
	b = binary.LittleEndian.AppendUint16(b, uint16(len(path)))
	return append(b, path...), nil
}

// Boot loads and starts the ROM file at path ($07, section 15.4). The
// response comes once the game runs, which takes up to a few seconds.
func (s *Session) Boot(ctx context.Context, path string) error {
	p, err := bootPayload(path)
	if err != nil {
		return err
	}
	_, err = s.call(ctx, opBoot, p)
	return err
}
