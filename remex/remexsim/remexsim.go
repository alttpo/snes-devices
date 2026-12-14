// Package remexsim simulates an emulated FXPAK that speaks the Remex (Retro
// Memory Extensions) protocol on TCP, as snes9x-remex's remex/ does (see
// sd2snes src/REMEX.md, section 14), for tests that have no emulator or
// hardware.
//
// The protocol model follows the firmware: region sets and their region pool,
// watchers (REMEX.md section 8.4: a watcher fires when its counter changes to
// a matching value, and the matching values the counter passed over since the
// last evaluation count as skips), out-of-band events with skip counting when
// the host falls behind, CMD space, SRAM auto-save state, sequence checking,
// the filesystem opcodes on an in-memory card (fs.go), and console control
// and device information (control.go).
// A frame clock (RunFrames) stands in for the SNES: it bumps a counter byte at
// the SNES frame rate and lets the test change memory each frame.
//
// Time is not modelled unless SetByteTime is called: then the device is busy
// for that long per byte of memory it reads (FXPAKProByteTime models the
// hardware), and frames that arrive while it is busy are not evaluated, as on
// an FXPAK whose watchers ask for more than it can read in a frame.
package remexsim

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"time"
)

// NTSCFrameRate is the SNES's NTSC frame rate, in Hz: a 21.477 MHz master
// clock and 357366 master cycles per frame (on average, with the short
// scanline every other frame).
const NTSCFrameRate = 21477272.727 / 357366

// FXPAKProByteTime is how long an FXPAK Pro takes per byte it reads and
// sends, end to end, as measured (sd2snes src/REMEX-FS-HANDOFF.md 8.4): a
// watcher gets every frame up to about 8 KiB per frame, and large reads run at
// about 490 KiB/s.
const FXPAKProByteTime = 2 * time.Microsecond

// device limits, as the first firmware has them
const (
	MaxSets     = 32
	MaxWatchers = 16
	RegionPool  = 256
)

const (
	cmdStart = 0x2A00
	cmdEnd   = 0x2E00

	opExit       = 0x00
	opHello      = 0x01
	opAutoSave   = 0x02
	opSyncSRAM   = 0x03
	opSetDefine  = 0x10
	opSetFree    = 0x11
	opSetClear   = 0x12
	opRead       = 0x20
	opWrite      = 0x30
	opWatchAdd   = 0x40
	opWatchDel   = 0x41
	opWatchClear = 0x42
	opCMDRead    = 0x50
	opCMDWrite   = 0x51
	opWatchEvent = 0xC0

	legacyOpEscape = 0x10

	// the host is behind when this much is queued for it; a watcher that
	// fires then is skipped (the firmware's rule is half its 1 KiB transmit
	// buffer, which on TCP becomes the socket's backlog)
	txBacklogLimit = 64 << 10
)

type status uint8

const (
	statusOK status = iota
	statusBadSeq
	statusBadOpcode
	statusBadLength
	statusBadArgument
	statusBadAddress
	statusIDRange
	statusIDInUse
	statusIDNotFound
	statusSetInUse
	statusNoResources
	statusBusy
	statusNotAvailable
	statusIOError
	statusBadPath
	statusDiskFull
)

type region struct {
	addr uint32
	size int
}

type set struct {
	regions []region
	total   int
	refs    int
}

type watcher struct {
	bAddr   uint32
	mask    uint8
	n       uint8
	set     uint8
	last    uint8 // b at the last evaluation (or at registration)
	skipped uint8 // matching frames skipped since the last event
}

// Stats counts what the device has done since it started.
type Stats struct {
	Frames      uint64
	Events      uint64 // watcher events sent
	Skips       uint64 // matching frames skipped: the host was behind, or the device too busy to evaluate
	Missed      uint64 // frames the device was too busy to evaluate (with SetByteTime)
	Connections uint64
	Requests    map[uint8]uint64 // Remex requests by opcode
	Resets      uint64           // $05 resets done
	MenuResets  uint64           // returns to the menu ($06, or a boot from an MSU-1 game)
	Boots       uint64           // $07 boots done
}

// Device is a simulated Remex device listening on TCP.
type Device struct {
	ln net.Listener

	mu       sync.Mutex
	mem      []byte // the FXPAK address space, $000000-$FFFFFF
	cmd      [cmdEnd - cmdStart]byte
	autoSave uint8 // the auto-save state byte: bit 0 enabled, bit 1 overridden
	stats    Stats

	conn      *conn // the connection acting as the open port, if any
	inRemex   bool
	expectSeq uint8
	oobSeq    uint8
	sets      [MaxSets]*set
	poolUsed  int
	watchers  [MaxWatchers]*watcher
	fs        *filesystem
	console   console

	byteTime  time.Duration // see SetByteTime
	busyUntil time.Time

	// FWVersion is reported in the hello.
	FWVersion uint32

	closed chan struct{}
	wg     sync.WaitGroup
}

// Listen starts a device on addr, such as "127.0.0.1:0".
func Listen(addr string) (*Device, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	d := &Device{
		ln:        ln,
		mem:       make([]byte, 1<<24),
		autoSave:  1,
		FWVersion: 0x52454D58, // "REMX"
		closed:    make(chan struct{}),
		fs:        newFilesystem(),
		console:   newConsole(),
	}
	d.stats.Requests = map[uint8]uint64{}
	d.wg.Add(1)
	go d.acceptLoop()
	return d, nil
}

// Addr is the address the device listens on.
func (d *Device) Addr() string { return d.ln.Addr().String() }

// Close stops the device and drops its connections.
func (d *Device) Close() error {
	select {
	case <-d.closed:
		return nil
	default:
	}
	close(d.closed)
	err := d.ln.Close()
	d.mu.Lock()
	if d.conn != nil {
		_ = d.conn.c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
	return err
}

// SetByteTime makes the device busy for t per byte of memory it reads, for
// requests and watcher events alike (0, the default, turns it off). While it
// is busy, frames are not evaluated: watchers see the counter jump and count
// the matching values it passed over as skips. FXPAKProByteTime models the
// hardware.
func (d *Device) SetByteTime(t time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byteTime = t
	d.busyUntil = time.Time{}
}

// Stats returns a copy of the device's counters.
func (d *Device) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.stats
	s.Requests = map[uint8]uint64{}
	for k, v := range d.stats.Requests {
		s.Requests[k] = v
	}
	return s
}

// Update runs f with the device's memory (the FXPAK address space) locked,
// then evaluates the watchers, as the device does after the SNES writes.
func (d *Device) Update(f func(mem []byte)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d.mem)
	d.evaluate()
}

// RunFrames runs a frame clock at hz until ctx ends: each frame increments the
// byte at counter, calls onFrame (if not nil) with the frame number and memory,
// then evaluates the watchers. The counter is updated last within a frame from
// the watchers' point of view, as SNES code that updates its data and then its
// frame counter would.
func (d *Device) RunFrames(ctx context.Context, counter uint32, hz float64, onFrame func(frame uint64, mem []byte)) {
	period := time.Duration(float64(time.Second) / hz)
	start := time.Now()
	for frame := uint64(1); ; frame++ {
		next := start.Add(time.Duration(frame) * period)
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-d.closed:
			t.Stop()
			return
		case <-t.C:
		}
		d.mu.Lock()
		if onFrame != nil {
			onFrame(frame, d.mem)
		}
		d.mem[counter]++
		d.stats.Frames++
		d.evaluate()
		d.mu.Unlock()
	}
}

func (d *Device) acceptLoop() {
	defer d.wg.Done()
	// Connections wait their turn: one at a time acts as the open port.
	queue := make(chan net.Conn, 64)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			select {
			case c := <-queue:
				d.serve(c)
			case <-d.closed:
				for {
					select {
					case c := <-queue:
						_ = c.Close()
					default:
						return
					}
				}
			}
		}
	}()
	for {
		c, err := d.ln.Accept()
		if err != nil {
			return
		}
		select {
		case queue <- c:
		default:
			_ = c.Close()
		}
	}
}

// conn is the open port: a TCP connection and its queue of bytes to send.
type conn struct {
	c      net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	out    []byte
	closed bool
}

func (c *conn) queue(b []byte) {
	c.mu.Lock()
	c.out = append(c.out, b...)
	c.cond.Signal()
	c.mu.Unlock()
}

func (c *conn) backlog() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.out)
}

func (c *conn) writeLoop() {
	buf := make([]byte, 0, 64<<10)
	for {
		c.mu.Lock()
		for len(c.out) == 0 && !c.closed {
			c.cond.Wait()
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		buf = append(buf[:0], c.out...)
		c.out = c.out[:0]
		c.mu.Unlock()
		if _, err := c.c.Write(buf); err != nil {
			_ = c.c.Close()
			return
		}
	}
}

func (d *Device) serve(nc net.Conn) {
	c := &conn{c: nc}
	c.cond = sync.NewCond(&c.mu)
	select {
	case <-d.closed:
		_ = nc.Close()
		return
	default:
	}

	d.mu.Lock()
	d.conn = c
	d.stats.Connections++
	d.resetLocked()
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		c.writeLoop()
		close(done)
	}()

	var in []byte
	buf := make([]byte, 64<<10)
	for {
		n, err := nc.Read(buf)
		if n > 0 {
			d.mu.Lock()
			in = append(in, buf[:n]...)
			in = d.process(in)
			d.evaluate()
			d.mu.Unlock()
		}
		if err != nil {
			break
		}
	}

	// closing the port drops DTR: reset everything
	d.mu.Lock()
	d.resetLocked()
	d.conn = nil
	d.mu.Unlock()
	c.mu.Lock()
	c.closed = true
	c.cond.Signal()
	c.mu.Unlock()
	<-done
	_ = nc.Close()
}

// resetLocked returns the device to legacy mode with no sets, watchers or
// auto-save override.
func (d *Device) resetLocked() {
	d.inRemex = false
	d.expectSeq, d.oobSeq = 0, 0
	d.sets = [MaxSets]*set{}
	d.poolUsed = 0
	d.watchers = [MaxWatchers]*watcher{}
	d.fs.closeAll()
	d.autoSave &^= 2
	d.autoSave |= 1 // follow the config, which has auto-save on
}

func (d *Device) send(op, seq uint8, st status, payload ...[]byte) {
	n := 0
	for _, p := range payload {
		n += len(p)
	}
	b := make([]byte, 5, 5+n)
	b[0], b[1], b[2] = op, seq, byte(st)
	binary.LittleEndian.PutUint16(b[3:], uint16(n))
	for _, p := range payload {
		b = append(b, p...)
	}
	d.conn.queue(b)
}

func (d *Device) hello(nonce []byte) []byte {
	h := make([]byte, 20)
	copy(h, nonce)
	h[4], h[5], h[6], h[7] = 1, MaxSets, MaxWatchers, d.autoSave
	binary.LittleEndian.PutUint16(h[8:], RegionPool)
	binary.LittleEndian.PutUint32(h[10:], d.FWVersion)
	features := d.consoleFeatures()
	if d.fs.enabled {
		features |= FeatureFilesystem
	}
	binary.LittleEndian.PutUint32(h[16:], features)
	return h
}

// process consumes whole requests from in and returns what is left.
func (d *Device) process(in []byte) []byte {
	for {
		if !d.inRemex {
			if len(in) < 512 {
				return in
			}
			blk := in[:512]
			in = in[512:]
			if string(blk[:4]) == "USBA" && blk[4] == legacyOpEscape && blk[6] == 0 && blk[7] == 1 {
				d.inRemex = true
				d.expectSeq = 0
				d.send(opHello, 0xFF, statusOK, d.hello(blk[8:12]))
				continue
			}
			// an emulated device offers no other legacy command
			rsp := make([]byte, 512)
			copy(rsp, "USBA")
			rsp[4], rsp[5] = 0x0F, 1
			d.conn.queue(rsp)
			continue
		}

		if len(in) < 4 {
			return in
		}
		n := int(binary.LittleEndian.Uint16(in[2:]))
		if len(in) < 4+n {
			return in
		}
		op, seq, pl := in[0], in[1], in[4:4+n]
		in = in[4+n:]
		d.stats.Requests[op]++

		if seq != d.expectSeq {
			want := d.expectSeq
			d.expectSeq = seq + 1
			d.send(op&0x7F, seq, statusBadSeq, []byte{want})
			continue
		}
		d.expectSeq = seq + 1
		if op == opExit {
			st := statusOK
			if n != 0 {
				st = statusBadLength
			}
			d.send(op, seq, st)
			if st == statusOK {
				// back to legacy; the session's state goes with it
				d.resetLocked()
			}
			continue
		}
		st, rsp := d.handle(op, pl)
		d.send(op&0x7F, seq, st, rsp)
	}
}

func decodeRegion(b []byte) region {
	size := int(b[3])
	if size == 0 {
		size = 256
	}
	return region{addr: uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16, size: size}
}

func (r region) valid() bool { return int(r.addr)+r.size <= 1<<24 }

func (d *Device) read(rs []region) []byte {
	var out []byte
	for _, r := range rs {
		out = append(out, d.mem[r.addr:int(r.addr)+r.size]...)
	}
	d.busy(len(out))
	return out
}

// busy accounts for reading n bytes of memory (SetByteTime).
func (d *Device) busy(n int) {
	if d.byteTime <= 0 {
		return
	}
	now := time.Now()
	if d.busyUntil.Before(now) {
		d.busyUntil = now
	}
	d.busyUntil = d.busyUntil.Add(time.Duration(n) * d.byteTime)
}

func (d *Device) handle(op uint8, pl []byte) (status, []byte) {
	switch {
	case op == opHello:
		if len(pl) != 4 {
			return statusBadLength, nil
		}
		return statusOK, d.hello(pl)

	case op == opAutoSave:
		if len(pl) != 1 {
			return statusBadLength, nil
		}
		switch pl[0] {
		case 0:
			d.autoSave = 2
		case 1:
			d.autoSave = 3
		case 2:
			d.autoSave = 1
		default:
			return statusBadArgument, nil
		}
		return statusOK, []byte{d.autoSave}

	case op == opSyncSRAM:
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		return statusOK, nil

	case op == opSetDefine:
		if len(pl) < 2 || len(pl) != 2+4*int(pl[1]) {
			return statusBadLength, nil
		}
		id, count := pl[0], int(pl[1])
		switch {
		case id >= MaxSets:
			return statusIDRange, nil
		case d.sets[id] != nil:
			return statusIDInUse, nil
		case count == 0:
			return statusBadArgument, nil
		case d.poolUsed+count > RegionPool:
			return statusNoResources, nil
		}
		s := &set{}
		for i := 0; i < count; i++ {
			r := decodeRegion(pl[2+4*i:])
			if !r.valid() {
				return statusBadAddress, nil
			}
			s.regions = append(s.regions, r)
			s.total += r.size
		}
		d.sets[id] = s
		d.poolUsed += count
		return statusOK, []byte{byte(s.total), byte(s.total >> 8)}

	case op == opSetFree:
		if len(pl) != 1 {
			return statusBadLength, nil
		}
		switch id := pl[0]; {
		case id >= MaxSets:
			return statusIDRange, nil
		case d.sets[id] == nil:
			return statusIDNotFound, nil
		case d.sets[id].refs > 0:
			return statusSetInUse, nil
		default:
			d.poolUsed -= len(d.sets[id].regions)
			d.sets[id] = nil
			return statusOK, nil
		}

	case op == opSetClear:
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		for _, s := range d.sets {
			if s != nil && s.refs > 0 {
				return statusSetInUse, nil
			}
		}
		d.sets = [MaxSets]*set{}
		d.poolUsed = 0
		return statusOK, nil

	case op == opRead:
		if len(pl) != 1 {
			return statusBadLength, nil
		}
		switch id := pl[0]; {
		case id >= MaxSets:
			return statusIDRange, nil
		case d.sets[id] == nil:
			return statusIDNotFound, nil
		default:
			return statusOK, d.read(d.sets[id].regions)
		}

	case op > opRead && op <= opRead|0x0F:
		count := int(op & 0x0F)
		if len(pl) != 4*count {
			return statusBadLength, nil
		}
		rs := make([]region, count)
		for i := range rs {
			rs[i] = decodeRegion(pl[4*i:])
			if !rs[i].valid() {
				return statusBadAddress, nil
			}
		}
		return statusOK, d.read(rs)

	case op == opWrite:
		if len(pl) < 1 {
			return statusBadLength, nil
		}
		id := pl[0]
		if id >= MaxSets {
			return statusIDRange, nil
		}
		s := d.sets[id]
		if s == nil {
			return statusIDNotFound, nil
		}
		if len(pl) != 1+s.total {
			return statusBadLength, nil
		}
		data := pl[1:]
		for _, r := range s.regions {
			copy(d.mem[r.addr:], data[:r.size])
			data = data[r.size:]
		}
		return statusOK, nil

	case op > opWrite && op <= opWrite|0x0F:
		type w struct {
			r    region
			data []byte
		}
		var ws []w
		for i := 0; i < int(op&0x0F); i++ {
			if len(pl) < 4 {
				return statusBadLength, nil
			}
			r := decodeRegion(pl)
			if len(pl) < 4+r.size {
				return statusBadLength, nil
			}
			if !r.valid() {
				return statusBadAddress, nil
			}
			ws = append(ws, w{r, pl[4 : 4+r.size]})
			pl = pl[4+r.size:]
		}
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		for _, w := range ws {
			copy(d.mem[w.r.addr:], w.data)
		}
		return statusOK, nil

	case op == opWatchAdd:
		if len(pl) != 7 {
			return statusBadLength, nil
		}
		wid, bAddr, k, n, sid := pl[0], uint32(pl[1])|uint32(pl[2])<<8|uint32(pl[3])<<16, pl[4], pl[5], pl[6]
		switch {
		case wid >= MaxWatchers || sid >= MaxSets:
			return statusIDRange, nil
		case d.watchers[wid] != nil:
			return statusIDInUse, nil
		case d.sets[sid] == nil:
			return statusIDNotFound, nil
		case k > 8 || int(n) >= 1<<k:
			return statusBadArgument, nil
		}
		// the current value of b does not fire, even if it matches
		w := &watcher{bAddr: bAddr, mask: uint8(1<<k - 1), n: n, set: sid, last: d.mem[bAddr]}
		d.watchers[wid] = w
		d.sets[sid].refs++
		return statusOK, nil

	case op == opWatchDel:
		if len(pl) != 1 {
			return statusBadLength, nil
		}
		switch wid := pl[0]; {
		case wid >= MaxWatchers:
			return statusIDRange, nil
		case d.watchers[wid] == nil:
			return statusIDNotFound, nil
		default:
			d.sets[d.watchers[wid].set].refs--
			d.watchers[wid] = nil
			return statusOK, nil
		}

	case op == opWatchClear:
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		for i, w := range d.watchers {
			if w != nil {
				d.sets[w.set].refs--
				d.watchers[i] = nil
			}
		}
		return statusOK, nil

	case op == opCMDRead:
		if len(pl) != 4 {
			return statusBadLength, nil
		}
		addr, size := int(binary.LittleEndian.Uint16(pl)), int(binary.LittleEndian.Uint16(pl[2:]))
		if size == 0 {
			return statusBadArgument, nil
		}
		if addr < cmdStart || addr+size > cmdEnd {
			return statusBadAddress, nil
		}
		return statusOK, append([]byte(nil), d.cmd[addr-cmdStart:addr-cmdStart+size]...)

	case op == opCMDWrite:
		if len(pl) < 3 {
			return statusBadLength, nil
		}
		addr, data := int(binary.LittleEndian.Uint16(pl)), pl[2:]
		if addr < cmdStart || addr+len(data) > cmdEnd {
			return statusBadAddress, nil
		}
		copy(d.cmd[addr-cmdStart:], data)
		return statusOK, nil

	case op >= opFSInfo && op <= opFSReadDir:
		return d.fs.handle(op, pl)

	case op >= opInfo && op <= opBoot:
		return d.handleControl(op, pl)
	}
	return statusBadOpcode, nil
}

// evaluate runs one watcher pass (REMEX.md section 8.4), unless the device is
// still busy (SetByteTime): then the frame goes unevaluated, and the next pass
// counts its matching values as skips.
//
// The firmware shares one read of b per pass among watchers on the same
// address, and reads it again only once 16 ms have passed since (when a frame
// may have been missed); here memory cannot change during a pass, so each
// watcher reading b once gives the same result.
func (d *Device) evaluate() {
	if !d.inRemex || d.conn == nil {
		return
	}
	if d.byteTime > 0 && time.Now().Before(d.busyUntil) {
		d.stats.Missed++
		return
	}
	for i, w := range d.watchers {
		if w == nil {
			continue
		}
		b := d.mem[w.bAddr]
		if b == w.last {
			continue
		}
		w.addSkips(passed(w, w.last, b), &d.stats)
		w.last = b
		if b&w.mask == w.n {
			d.fire(uint8(i), w, b)
		}
	}
}

// passed counts the values strictly between last and b, counting upward modulo
// 256, that match (v & mask) == n: the matching frames b passed over, if it
// counts frames.
func passed(w *watcher, last, b uint8) uint64 {
	d := uint32(b - last)
	period := uint32(w.mask) + 1
	// first step t >= 1 with (last + t) & mask == n
	t0 := uint32((w.n-last-1)&w.mask) + 1
	if d < 1+t0 {
		return 0
	}
	return uint64((d-1-t0)/period + 1)
}

func (w *watcher) addSkips(n uint64, s *Stats) {
	s.Skips += n
	if t := uint64(w.skipped) + n; t > 255 {
		w.skipped = 255
	} else {
		w.skipped = uint8(t)
	}
}

func (d *Device) fire(wid uint8, w *watcher, b uint8) {
	if d.conn.backlog() > txBacklogLimit {
		w.addSkips(1, &d.stats)
		return
	}
	d.send(opWatchEvent, d.oobSeq, statusOK, []byte{wid, b, w.skipped}, d.read(d.sets[w.set].regions))
	d.oobSeq++
	w.skipped = 0
	d.stats.Events++
}
