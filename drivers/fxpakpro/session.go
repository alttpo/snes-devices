package fxpakpro

// Watch sessions (README.USB-Extensions.md sections 7-8). While a session is
// open the device sends records, not response blocks: events from its
// watchers, unprompted, and one reply record per $16, $17 or $18 command. A
// reader goroutine owns the port's input for the whole session. It hands
// events to the watches (watch.go) and replies to the command waiting for
// them.
//
// The driver always opens packed sessions ($15 with EXT) and sends $16-$18 as
// 64-byte commands when they fit, which is what makes a round trip as fast as
// a VGET (README.USB-Extensions.md section 5.4).
//
// d.sess is only read or changed inside a transaction, that is while holding
// d.port, so it never changes under a command. A legacy command (transact)
// ends the session first; sessionTransact opens it first if watches want one.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/alttpo/snes-devices/devices"
)

// record tags
const (
	recEvent    = 0x01
	recEnd      = 0x02
	recGet      = 0x03
	recPut      = 0x04
	recRejected = 0x05
)

// command limits inside a session
const (
	maxRegionSize      = 256
	maxSessionRegions  = 126 // $16 and $17 with a 512-byte command
	maxShortRegions    = 14  // $16 and $17 with a 64-byte command
	sessionReplyWithin = 5 * time.Second
)

// region is one region entry: at most 256 bytes at a 24-bit address.
type region struct {
	addr uint32
	size int
}

func putRegion(b []byte, r region) {
	b[0] = byte(r.size) // 256 is sent as 0
	b[1] = byte(r.addr >> 16)
	b[2] = byte(r.addr >> 8)
	b[3] = byte(r.addr)
}

type record struct {
	tag     uint8
	a, b, c uint8
	data    []byte
}

// session is an open watch session.
type session struct {
	d *Device
	// layout is what the session's $15 set up; adopt may swap in another
	// that sets up the same watchers (watch.go)
	layout atomic.Pointer[watchLayout]

	// replies carries the reply records, in command order. Only one command
	// is outstanding at a time, so the reader never blocks on it.
	replies chan record
	// expectGet is the data length of the $03 reply the reader expects next.
	// Set before the $16 is sent, while holding d.port.
	expectGet int

	done chan struct{} // closed when the reader has stopped
	err  error         // why the reader stopped, nil after a $02 record; read after done
}

// debugEvents also traces each event record (60 or more a second).
var debugEvents = os.Getenv("FXPAK_TRACE_EVENTS") != ""

// watcherEntrySize is the size of a $15 WATCH watcher entry.
const watcherEntrySize = 8

// errSessionLost is the cause when the session ends without a $02 record.
var errSessionLost = errors.New("watch session lost")

// openSession sends $15 for layout and, if the device opens the session,
// starts its reader. It runs inside a transaction. A nonzero status is
// returned as a non-fatal error.
func (d *Device) openSession(ctx context.Context, layout *watchLayout) (*session, error) {
	const op = "watch"

	// the command stream: header, watcher entries, region entries
	n := layout.regions
	stream := make([]byte, 10, 10+watcherEntrySize*len(layout.groups)+4*n)
	copy(stream, "USBA")
	stream[4] = byte(OpWATCH)
	stream[5] = byte(SpaceSNES)
	stream[6] = byte(FlagEXT | FlagDATA64B)
	stream[7] = byte(len(layout.groups))
	binary.BigEndian.PutUint16(stream[8:], uint16(n))
	// watcher entry: b_space, b_addr u24, k, n, r_space, R
	for _, g := range layout.groups {
		bs, b, _ := watchSpace(g.key.counter, 1)
		stream = append(stream,
			byte(bs), byte(b>>16), byte(b>>8), byte(b),
			g.key.bits, g.key.phase, byte(g.key.readSpace), byte(len(g.regions)))
	}
	for _, g := range layout.groups {
		for _, r := range g.regions {
			var e [4]byte
			putRegion(e[:], r)
			stream = append(stream, e[:]...)
		}
	}

	tracef("$15: %d watchers, %d regions, %d stream bytes\n", len(layout.groups), n, len(stream))
	for i, g := range layout.groups {
		tracef("$15: watcher %d: counter $%06X k=%d n=%d space %d total %d: %s\n", i, g.key.counter, g.key.bits, g.key.phase, g.key.readSpace, g.total, regionsString(g.regions))
	}
	cmd := make([]byte, 512)
	copy(cmd, stream)
	if err := sendSerial(ctx, d.f, cmd); err != nil {
		return nil, d.FatalError(err)
	}
	if len(stream) > 512 {
		if err := sendSerialChunked(ctx, d.f, 64, stream[512:]); err != nil {
			return nil, d.FatalError(err)
		}
	}

	rsp, err := d.recvResponse(ctx, op, make([]byte, 512))
	if err != nil {
		return nil, err
	}
	if st := rsp[5]; st != 0 {
		return nil, d.statusError(op, st)
	}

	s := &session{
		d:       d,
		replies: make(chan record, 4),
		done:    make(chan struct{}),
	}
	s.layout.Store(layout)
	go s.run()
	if debugLog != nil {
		debugLog.Printf("watch session open: %d watchers, %d regions\n", len(layout.groups), n)
	}
	return s, nil
}

// run reads records until the session ends.
func (s *session) run() {
	defer close(s.done)
	err := s.read()
	s.err = err
	if err != nil {
		// The stream is out of step or the port is gone; only reopening the
		// port gets the device back (section 11.1).
		ferr := s.d.FatalError(fmt.Errorf("%w: %v", errSessionLost, err))
		s.d.watch.failAll(ferr)
		s.d.f.abandon()
	}
}

func (s *session) read() error {
	f := s.d.f
	hdr := make([]byte, 4)
	for {
		// wait for a record as long as it takes; the device may have nothing
		// to send for a long time (no watchers fire while the game is paused)
		n := 0
		for n < len(hdr) {
			if f.closed.Load() {
				return errPortAbandoned
			}
			if n == 0 {
				if err := f.SetReadTimeout(safeTimeout); err != nil {
					return err
				}
				m, err := f.Read(hdr)
				if err != nil {
					return err
				}
				n += max(m, 0)
				continue
			}
			// the rest of a record arrives promptly
			if _, err := readExact(context.Background(), f, uint32(len(hdr)-n), hdr[n:]); err != nil {
				return err
			}
			n = len(hdr)
		}

		rec := record{tag: hdr[0], a: hdr[1], b: hdr[2], c: hdr[3]}
		layout := s.layout.Load()
		size := 0
		switch rec.tag {
		case recEvent:
			if int(rec.a) >= len(layout.groups) {
				return fmt.Errorf("event for watcher %d of %d", rec.a, len(layout.groups))
			}
			size = layout.groups[rec.a].total
		case recGet:
			if rec.a == statusOK {
				size = s.expectGet
			}
		case recEnd, recPut, recRejected:
		case 'U':
			return errors.New("got a response block inside the session")
		default:
			tracef("unknown record header % x\n", hdr)
			return fmt.Errorf("unknown record tag $%02x", rec.tag)
		}
		if size > 0 {
			rec.data = make([]byte, size)
			if _, err := readExact(context.Background(), f, uint32(size), rec.data); err != nil {
				return err
			}
		}

		if traceLog != nil && (rec.tag != recEvent || debugEvents) {
			tracef("record $%02x %02x %02x %02x, %d data bytes\n", rec.tag, rec.a, rec.b, rec.c, len(rec.data))
		}
		if rec.tag == recEvent {
			s.d.watch.dispatch(layout, int(rec.a), rec.b, rec.c, rec.data)
			continue
		}
		s.replies <- rec
		if rec.tag == recEnd {
			return nil
		}
	}
}

// reply waits for the next reply record.
func (s *session) reply(ctx context.Context, op string, tag uint8) (record, error) {
	timer := time.NewTimer(max(sessionReplyWithin, noDataTimeout))
	defer timer.Stop()
	select {
	case rec := <-s.replies:
		if rec.tag != tag {
			return rec, s.d.FatalError(fmt.Errorf("%s: expected record $%02x, got $%02x", op, tag, rec.tag))
		}
		return rec, nil
	case <-s.done:
		// a reply may have been queued just before the reader stopped
		select {
		case rec := <-s.replies:
			if rec.tag == tag {
				return rec, nil
			}
		default:
		}
		err := s.err
		if err == nil {
			err = errors.New("session ended")
		}
		return record{}, s.d.FatalError(fmt.Errorf("%s: %w: %v", op, errSessionLost, err))
	case <-timer.C:
		return record{}, s.d.FatalError(fmt.Errorf("%s: no reply from the device", op))
	}
}

// fail ends the session for good after a command could not complete: the
// port is abandoned, which stops the reader.
func (s *session) fail(err error) {
	s.d.f.abandon()
	<-s.done
	s.d.sess = nil
	s.d.watch.failAll(err)
}

// end sends $18 and waits for the reader to stop. It runs inside a
// transaction.
func (s *session) end(ctx context.Context) error {
	const op = "watch end"
	tracef("$18\n")
	cmd := make([]byte, 64)
	copy(cmd, "USBA")
	cmd[4] = byte(OpWATCH_END)
	cmd[6] = byte(FlagEXT)
	if err := sendSerial(ctx, s.d.f, cmd); err != nil {
		err = s.d.FatalError(err)
		s.fail(err)
		return err
	}
	if _, err := s.reply(ctx, op, recEnd); err != nil {
		s.fail(err)
		return err
	}
	<-s.done
	s.d.sess = nil
	if debugLog != nil {
		debugLog.Printf("watch session ended\n")
	}
	return nil
}

// memCommand builds a $16 or $17 command for regions in space sp, as a
// 64-byte command when they fit. For $17 data is the regions' bytes; what
// does not fit in the command block is returned as rest, for the data phase.
func memCommand(op opcode, sp space, regions []region, data []byte) (cmd, rest []byte) {
	size := 512
	flags := server_flags(0)
	if len(regions) <= maxShortRegions {
		size = 64
		flags |= FlagEXT
	}
	if op == OpWATCH_PUT {
		flags |= FlagDATA64B
	}
	cmd = make([]byte, size)
	copy(cmd, "USBA")
	cmd[4] = byte(op)
	cmd[5] = byte(sp)
	cmd[6] = byte(flags)
	cmd[7] = byte(len(regions))
	p := 8
	for _, r := range regions {
		putRegion(cmd[p:], r)
		p += 4
	}
	n := copy(cmd[p:], data)
	return cmd, data[n:]
}

// sessionGet reads regions in space sp with one $16. It runs inside a
// session transaction.
func (s *session) get(ctx context.Context, sp space, regions []region) ([]byte, error) {
	const op = "watch get"
	total := 0
	for _, r := range regions {
		total += r.size
	}
	cmd, _ := memCommand(OpWATCH_GET, sp, regions, nil)
	s.expectGet = total
	tracef("$16 space %d, %d bytes: %s\n", sp, total, regionsString(regions))
	if err := sendSerial(ctx, s.d.f, cmd); err != nil {
		err = s.d.FatalError(err)
		s.fail(err)
		return nil, err
	}
	rec, err := s.reply(ctx, op, recGet)
	if err != nil {
		s.fail(err)
		return nil, err
	}
	if rec.a != statusOK {
		return nil, s.d.statusError(op, rec.a)
	}
	return rec.data, nil
}

// put writes data to regions in space sp with one $17. It runs inside a
// session transaction.
func (s *session) put(ctx context.Context, sp space, regions []region, data []byte) error {
	const op = "watch put"
	cmd, rest := memCommand(OpWATCH_PUT, sp, regions, data)
	tracef("$17 space %d, %d bytes (%d past the command): %s\n", sp, len(data), len(rest), regionsString(regions))
	if err := sendSerial(ctx, s.d.f, cmd); err != nil {
		err = s.d.FatalError(err)
		s.fail(err)
		return err
	}
	if len(rest) > 0 {
		if err := sendSerialChunked(ctx, s.d.f, 64, rest); err != nil {
			err = s.d.FatalError(err)
			s.fail(err)
			return err
		}
	}
	rec, err := s.reply(ctx, op, recPut)
	if err != nil {
		s.fail(err)
		return err
	}
	if rec.a != statusOK {
		return s.d.statusError(op, rec.a)
	}
	return nil
}

// ensureSession brings the watch session in line with the watches: it opens,
// ends or reopens it as their layout requires. It runs inside a transaction.
func (d *Device) ensureSession(ctx context.Context) error {
	layout := d.watch.layout()
	if s := d.sess; s != nil {
		cur := s.layout.Load()
		if layout == cur {
			return nil
		}
		if layout != nil && cur.sameAs(layout) {
			// only the watches' use of the events changed
			d.watch.adopt(s, layout)
			return nil
		}
		if err := s.end(ctx); err != nil {
			return err
		}
	}
	if layout == nil {
		return nil
	}
	s, err := d.openSession(ctx, layout)
	if err != nil {
		return err
	}
	d.sess = s
	return nil
}

// sessionTransact runs fn in a transaction with the watch session in line
// with the watches, opening it first if they want one. fn gets a nil session
// if they do not; it then uses legacy commands, as transact does.
//
// The caller must hold the operation lock (see lockOp).
func sessionTransact[T any](d *Device, ctx context.Context, op string, fn func(ctx context.Context, t *txn, s *session) (T, error)) (T, error) {
	return transactRaw(d, ctx, op, func(ctx context.Context, t *txn) (res T, err error) {
		if err = d.ensureSession(ctx); err != nil {
			if devices.IsFatal(err) {
				d.watch.failAll(err)
				return
			}
			// the device refused the watches; they fail, and fn carries on
			// without them
			d.watch.failAll(fmt.Errorf("opening the watch session: %w", err))
		}
		return fn(ctx, t, d.sess)
	})
}

// endSession ends the watch session, if one is open, before a legacy command.
// It runs inside a transaction.
func (d *Device) endSession(ctx context.Context) error {
	if d.sess == nil {
		return nil
	}
	return d.sess.end(ctx)
}

// syncSession brings the watch session in line with the watches. The caller
// holds the operation lock.
func (d *Device) syncSession(ctx context.Context) error {
	_, err := transactRaw(d, ctx, "watch", func(ctx context.Context, _ *txn) (_ struct{}, err error) {
		err = d.ensureSession(ctx)
		if err != nil && devices.IsFatal(err) {
			d.watch.failAll(err)
			d.f.abandon()
		}
		return
	})
	return err
}
