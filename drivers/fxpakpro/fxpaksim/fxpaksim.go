// Package fxpaksim simulates an FXPAK that speaks the USBA command protocol
// with the USB protocol extensions (sd2snes README.USB-Extensions.md), over
// TCP, as an emulator serving the protocol does. It is for tests that have no
// hardware or emulator.
//
// The model follows the firmware: commands of 512 bytes, or 64 for VGET,
// VPUT and $16-$18 with EXT; data phases in 512- or 64-byte blocks; the
// filesystem opcodes on an in-memory card (fs.go); SRAM auto-save state; and
// watch sessions (session.go) with the firmware's watcher rules. A connection
// stands for the open port: when it closes, the session ends and the
// auto-save override is cleared, as when the host drops DTR. Connections are
// served one at a time; others wait unread until the open one closes.
//
// Frames are driven by the test: Frame advances a counter byte and evaluates
// the watchers, and Run does so at the SNES frame rate.
package fxpaksim

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// NTSCFrameRate is the SNES's NTSC frame rate, in Hz.
const NTSCFrameRate = 21477272.727 / 357366

// limits reported in INFO
const (
	MaxWatchers = 16
	MaxRegions  = 256
)

// Caps is the ext_caps the simulator reports by default: everything but
// sd2snes+'s CRC key mode and BREAK.
const Caps = 0xFFB

// CRCBudget is how many bytes one $10 CRC command hashes before it returns
// a resume point; the firmware reads for about 100 ms instead.
const CRCBudget = 65536

const (
	opGET = iota
	opPUT
	opVGET
	opVPUT
	opLS
	opMKDIR
	opRM
	opMV
	opRESET
	opBOOT
	opPOWER_CYCLE
	opINFO
	opMENU_RESET
	opSTREAM
	opTIME
	opRESPONSE
	opCRC // sd2snes+'s CRC (its src/filecrc.h), with this firmware's length
	opSTAT
	opTRUNCATE
	opSETINFO
	opSRAM
	opWATCH
	opWATCH_GET
	opWATCH_PUT
	opWATCH_END
)

const (
	spaceFILE = 0
	spaceSNES = 1
	spaceCMD  = 3
)

const (
	flagEXT    = 0x20
	flagNORESP = 0x40
	flag64B    = 0x80
)

const (
	stOK           = 0x00
	stBadArgument  = 0x80
	stNotAvailable = 0x81
	stRejected     = 0x83
)

// Stats counts what the device has done.
type Stats struct {
	Frames      uint64
	Events      uint64
	Skips       uint64 // matching values passed over between evaluations
	Connections uint64
	Commands    map[uint8]uint64 // by opcode
	Sessions    uint64           // $15 that opened a session
	SRAMSyncs   uint64
}

// Device is a simulated FXPAK listening on TCP.
type Device struct {
	ln net.Listener

	mu       sync.Mutex
	mem      []byte // the SNES space, $000000-$FFFFFF
	cmd      []byte // the CMD space, $0000-$FFFF
	fs       *filesystem
	autoSave uint8 // bit 0: on now; bit 1: overridden
	config   bool  // auto-save in the configuration
	hasSRAM  bool
	stats    Stats

	conn    *conn // the connection that is the open port
	counter uint32

	// ROM is the name INFO reports.
	ROM string

	// Version is the firmware version INFO reports, "1.11.2-sim" unless
	// set.
	Version string

	// LSFileInfo makes LS honour command byte 7, the file-info flags of
	// firmware v1.12.0, as that firmware does; without it the byte is
	// ignored. Set Version to 1.12.0 or later too, so that the driver asks.
	LSFileInfo bool

	// NoExtInfo makes INFO ignore the EXT flag, as firmware without the
	// extensions does: INFO+EXT then gets a plain INFO.
	NoExtInfo bool

	// ExtInfoOnly, if set, replaces the INFO+EXT reply's own records: area
	// 1 holds only these, as a firmware that implements part of the
	// extensions would send. The simulator still executes every opcode.
	ExtInfoOnly []byte

	// ExtInfoRecords1 and ExtInfoRecords2 are written into the INFO+EXT
	// reply's record areas, area 1 after the simulator's own records, as
	// other firmware's records would be (tag, len, payload each; 0s end an
	// area).
	ExtInfoRecords1, ExtInfoRecords2 []byte

	// CRCKeyMode makes $10 CRC serve sd2snes+'s key mode (command byte 16 =
	// 1). Without it the byte is ignored, as this firmware does. Report it
	// with ExtInfoOnly (ext_caps bit 2).
	CRCKeyMode bool

	// CRCBusy makes $10 CRC answer status 2, as sd2snes+ does outside its
	// menu.
	CRCBusy bool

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
		ln:       ln,
		mem:      make([]byte, 1<<24),
		cmd:      make([]byte, 1<<16),
		fs:       newFilesystem(),
		autoSave: 1,
		config:   true,
		hasSRAM:  true,
		ROM:      "/roms/game.sfc",
		closed:   make(chan struct{}),
	}
	d.stats.Commands = map[uint8]uint64{}
	d.wg.Add(1)
	go d.acceptLoop()
	return d, nil
}

// Addr is the address the device listens on.
func (d *Device) Addr() string { return d.ln.Addr().String() }

// Close stops the device and drops its connection.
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

// Stats returns a copy of the device's counters.
func (d *Device) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.stats
	s.Commands = map[uint8]uint64{}
	for k, v := range d.stats.Commands {
		s.Commands[k] = v
	}
	return s
}

// Read copies SNES-space memory at addr into p.
func (d *Device) Read(addr uint32, p []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(p, d.mem[addr:])
}

// Write copies p into SNES-space memory at addr.
func (d *Device) Write(addr uint32, p []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(d.mem[addr:], p)
}

// ReadCMD copies CMD-space memory at addr into p.
func (d *Device) ReadCMD(addr uint32, p []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(p, d.cmd[addr:])
}

// SetSRAM says whether the running game has SRAM ($14 mode 3 fails without).
func (d *Device) SetSRAM(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hasSRAM = on
}

// AutoSave returns the auto-save state byte: bit 0 on, bit 1 overridden.
func (d *Device) AutoSave() uint8 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.autoSave
}

// SetCounter sets the SNES-space address of the byte Frame increments.
func (d *Device) SetCounter(addr uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.counter = addr
}

// Frame is one SNES frame: change runs first (if not nil) with the SNES
// memory, then the counter byte goes up by one, and the watchers are
// evaluated.
func (d *Device) Frame(change func(mem []byte)) {
	d.mu.Lock()
	if change != nil {
		change(d.mem)
	}
	d.mem[d.counter]++
	d.stats.Frames++
	c := d.conn
	d.mu.Unlock()
	if c != nil {
		c.evaluate()
	}
}

// Run calls Frame at the SNES frame rate until stop is closed.
func (d *Device) Run(stop <-chan struct{}, change func(mem []byte)) {
	period := float64(time.Second) / NTSCFrameRate
	t := time.NewTicker(time.Duration(period))
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-d.closed:
			return
		case <-t.C:
			d.Frame(change)
		}
	}
}

// acceptLoop serves one connection at a time, as there is one port: further
// connections wait unread until it closes.
func (d *Device) acceptLoop() {
	defer d.wg.Done()
	for {
		nc, err := d.ln.Accept()
		if err != nil {
			return
		}
		c := &conn{d: d, c: nc}
		d.mu.Lock()
		d.conn = c
		d.stats.Connections++
		d.mu.Unlock()
		c.serve()
		d.mu.Lock()
		d.conn = nil
		// closing the port clears the override (section 11.1)
		d.autoSave = b2u(d.config)
		d.mu.Unlock()
	}
}

func b2u(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// conn is one connection: the open port.
type conn struct {
	d *Device
	c net.Conn

	wmu sync.Mutex // whole records and responses at a time

	smu  sync.Mutex
	sess *session // guarded by smu
}

func (c *conn) send(p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.c.Write(p)
	return err
}

func (c *conn) read(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(c.c, b)
	return b, err
}

// readBlocks reads n bytes sent in blocks of bs bytes, the last padded.
func (c *conn) readBlocks(n, bs int) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	b, err := c.read((n + bs - 1) / bs * bs)
	if err != nil {
		return nil, err
	}
	return b[:n], nil
}

// sendBlocks sends p in blocks of bs bytes, the last padded.
func (c *conn) sendBlocks(p []byte, bs int) error {
	if len(p) == 0 {
		return nil
	}
	b := make([]byte, (len(p)+bs-1)/bs*bs)
	copy(b, p)
	return c.send(b)
}

func response(status uint8) []byte {
	r := make([]byte, 512)
	copy(r, "USBA")
	r[4] = opRESPONSE
	r[5] = status
	return r
}

// readCommand reads one command block: 64 bytes for VGET, VPUT and $16-$18
// with EXT, else 512.
func (c *conn) readCommand() ([]byte, error) {
	for {
		b, err := c.read(64)
		if err != nil {
			return nil, err
		}
		if string(b[:4]) != "USBA" {
			// not a command: ignored, as the firmware does (data of a
			// rejected PUT, say)
			continue
		}
		op, flags := b[4], b[6]
		if op == opVGET || op == opVPUT || (op >= opWATCH_GET && op <= opWATCH_END && flags&flagEXT != 0) {
			return b, nil
		}
		rest, err := c.read(448)
		if err != nil {
			return nil, err
		}
		return append(b, rest...), nil
	}
}

func (c *conn) serve() {
	defer c.c.Close()
	defer c.endSession()
	for {
		cmd, err := c.readCommand()
		if err != nil {
			return
		}
		c.d.mu.Lock()
		c.d.stats.Commands[cmd[4]]++
		c.d.mu.Unlock()
		if c.inSession() {
			err = c.sessionCommand(cmd)
		} else {
			err = c.command(cmd)
		}
		if err != nil {
			return
		}
	}
}

func (c *conn) inSession() bool {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.sess != nil
}

var errClosed = errors.New("connection closed")

func (c *conn) command(cmd []byte) error {
	d := c.d
	op, sp, flags := cmd[4], cmd[5], cmd[6]
	var size uint32
	if len(cmd) == 512 {
		size = binary.BigEndian.Uint32(cmd[252:256])
	}
	switch op {
	case opINFO:
		r := response(stOK)
		d.mu.Lock()
		copy(r[16:252], d.ROM)
		d.mu.Unlock()
		binary.BigEndian.PutUint32(r[256:], 0x44000000)
		if d.Version != "" {
			copy(r[260:324], d.Version)
		} else {
			copy(r[260:], "1.11.2-sim")
		}
		copy(r[324:], "fxpaksim")
		if flags&flagEXT != 0 && !d.NoExtInfo {
			// INFO+EXT: the marker, then a record per value: caps,
			// version, limits
			clear(r[16:252])
			copy(r[16:], "USBA-EXT")
			rec := []byte{0x01, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0x02, 1, 1, 0x03, 1, MaxWatchers, 0x04, 2, 0, 0}
			binary.BigEndian.PutUint64(rec[2:], Caps)
			binary.BigEndian.PutUint16(rec[18:], MaxRegions)
			d.mu.Lock()
			if d.ExtInfoOnly != nil {
				rec = d.ExtInfoOnly
			}
			rec = append(rec[:len(rec):len(rec)], d.ExtInfoRecords1...)
			copy(r[24:252], rec)
			copy(r[388:512], d.ExtInfoRecords2)
			d.mu.Unlock()
		}
		return c.send(r)

	case opVGET:
		var out []byte
		d.mu.Lock()
		for i := 0; i < 8; i++ {
			e := cmd[32+4*i:]
			n := int(e[0])
			if n == 0 {
				continue
			}
			addr := uint32(e[1])<<16 | uint32(e[2])<<8 | uint32(e[3])
			out = append(out, d.space(sp)[addr:addr+uint32(n)]...)
		}
		d.mu.Unlock()
		return c.sendBlocks(out, 64)

	case opVPUT:
		total := 0
		for i := 0; i < 8; i++ {
			total += int(cmd[32+4*i])
		}
		data, err := c.readBlocks(total, 64)
		if err != nil {
			return err
		}
		d.mu.Lock()
		for i := 0; i < 8; i++ {
			e := cmd[32+4*i:]
			n := int(e[0])
			if n == 0 {
				continue
			}
			addr := uint32(e[1])<<16 | uint32(e[2])<<8 | uint32(e[3])
			copy(d.space(sp)[addr:], data[:n])
			data = data[n:]
		}
		d.mu.Unlock()
		return nil

	case opGET:
		if sp == spaceFILE {
			return c.getFile(cmd)
		}
		addr := binary.BigEndian.Uint32(cmd[256:260])
		r := response(stOK)
		binary.BigEndian.PutUint32(r[252:], size)
		d.mu.Lock()
		data := append([]byte(nil), d.space(sp)[addr:addr+size]...)
		d.mu.Unlock()
		if err := c.send(r); err != nil {
			return err
		}
		return c.sendBlocks(data, blockSize(flags))

	case opPUT:
		if sp == spaceFILE {
			return c.putFile(cmd)
		}
		addr := binary.BigEndian.Uint32(cmd[256:260])
		if err := c.send(response(stOK)); err != nil {
			return err
		}
		data, err := c.readBlocks(int(size), blockSize(flags))
		if err != nil {
			return err
		}
		d.mu.Lock()
		copy(d.space(sp)[addr:], data)
		d.mu.Unlock()
		return nil

	case opCRC:
		return c.crcCommand(cmd)

	case opLS:
		return c.listCommand(cmd)

	case opMKDIR, opRM, opMV, opSTAT, opTRUNCATE, opSETINFO:
		return c.fsCommand(cmd)

	case opBOOT, opRESET, opMENU_RESET:
		if flags&flagNORESP != 0 {
			return nil
		}
		return c.send(response(stOK))

	case opSRAM:
		return c.sram(cmd)

	case opWATCH:
		return c.watch(cmd)

	case opWATCH_GET, opWATCH_PUT, opWATCH_END:
		// outside a session (section 5.7)
		return c.send(response(stNotAvailable))
	}
	if flags&flagNORESP != 0 {
		return nil
	}
	return c.send(response(1))
}

func blockSize(flags uint8) int {
	if flags&flag64B != 0 {
		return 64
	}
	return 512
}

// space returns the memory of space sp. The caller holds d.mu.
func (d *Device) space(sp uint8) []byte {
	if sp == spaceCMD {
		return d.cmd
	}
	return d.mem
}

func (c *conn) sram(cmd []byte) error {
	d := c.d
	mode := cmd[7]
	d.mu.Lock()
	st := uint8(stOK)
	switch mode {
	case 0:
		d.autoSave = 2
	case 1:
		d.autoSave = 3
	case 2:
		d.autoSave = b2u(d.config)
	case 3:
		if !d.hasSRAM {
			st = stNotAvailable
		} else {
			d.stats.SRAMSyncs++
		}
	default:
		st = stBadArgument
	}
	r := response(st)
	r[6] = d.autoSave
	d.mu.Unlock()
	return c.send(r)
}
