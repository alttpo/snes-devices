// Package remextest has an in-process model of FXPAK firmware with Remex, for
// tests of Remex clients that run over a serial port.
package remextest

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/alttpo/snes-devices/remex"
	"go.bug.st/serial"
)

// Remex opcodes, as the fake counts them in Requests.
const (
	OpExit       = 0x00
	OpHello      = 0x01
	OpAutoSave   = 0x02
	OpSyncSRAM   = 0x03
	OpSetDefine  = 0x10
	OpSetFree    = 0x11
	OpSetClear   = 0x12
	OpRead       = 0x20
	OpWrite      = 0x30
	OpWatchAdd   = 0x40
	OpWatchDel   = 0x41
	OpWatchClear = 0x42
	OpCMDRead    = 0x50
	OpCMDWrite   = 0x51
	OpWatchEvent = 0xC0

	opLegacyEscape = 0x10
	// legacy opcodes
	opLegacyInfo     = 11
	opLegacyResponse = 15

	// CMD space, as the SNES sees it
	CMDStart = 0x2A00
	CMDEnd   = 0x2E00
	// first byte of the NMI exec hook
	CMDExe = 0x2C00
)

type (
	// Status and Region are remex's.
	Status = remex.Status
	Region = remex.Region
)

const (
	StatusOK           = remex.StatusOK
	StatusBadSeq       = remex.StatusBadSeq
	StatusBadOpcode    = remex.StatusBadOpcode
	StatusBadLength    = remex.StatusBadLength
	StatusBadArgument  = remex.StatusBadArgument
	StatusBadAddress   = remex.StatusBadAddress
	StatusIDInUse      = remex.StatusIDInUse
	StatusIDNotFound   = remex.StatusIDNotFound
	StatusNotAvailable = remex.StatusNotAvailable
)

// FakePort is a serial.Port backed by an in-process model of the
// firmware: legacy INFO, the Remex escape, BREAK, and the Remex opcodes. It is a
// protocol model only; timing is not modelled. Lock Mu to look at its state.
type FakePort struct {
	Mu      sync.Mutex
	cond    *sync.Cond
	In      []byte // host -> device, not yet consumed
	Out     []byte // device -> host
	timeout time.Duration
	closed  bool

	NoRemex   bool // firmware without Remex: rejects the escape
	Silent    bool // swallow everything (no hello, no responses)
	InRemex   bool
	expectSeq uint8
	OOBSeq    uint8

	Mem      []byte
	Cmd      [0x400]byte
	Sets     map[uint8][]Region
	Watchers map[uint8]FakeWatcher
	AutoSave uint8

	// counters for tests
	Breaks   int
	Escapes  int
	Infos    int
	Requests map[uint8]int
	ExeCodes [][]byte
}

// FakeWatcher is a registered watcher.
type FakeWatcher struct {
	BAddr   uint32
	K, N    uint8
	Set     uint8
	Skipped uint8
}

// NewFakePort returns a FakePort whose firmware has Remex.
func NewFakePort() *FakePort {
	p := &FakePort{
		Mem:      make([]byte, 1<<24),
		Sets:     map[uint8][]Region{},
		Watchers: map[uint8]FakeWatcher{},
		Requests: map[uint8]int{},
		timeout:  serial.NoTimeout,
	}
	p.cond = sync.NewCond(&p.Mu)
	return p
}

func (p *FakePort) SetReadTimeout(t time.Duration) error {
	p.Mu.Lock()
	p.timeout = t
	p.Mu.Unlock()
	return nil
}

func (p *FakePort) Read(b []byte) (int, error) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	var deadline time.Time
	if p.timeout >= 0 {
		deadline = time.Now().Add(p.timeout)
		t := time.AfterFunc(p.timeout, func() {
			p.Mu.Lock()
			p.cond.Broadcast()
			p.Mu.Unlock()
		})
		defer t.Stop()
	}
	for len(p.Out) == 0 {
		if p.closed {
			return 0, errors.New("fake port closed")
		}
		if p.timeout >= 0 && !time.Now().Before(deadline) {
			return 0, nil
		}
		p.cond.Wait()
	}
	n := copy(b, p.Out)
	p.Out = p.Out[n:]
	return n, nil
}

func (p *FakePort) Write(b []byte) (int, error) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if p.closed {
		return 0, errors.New("fake port closed")
	}
	p.In = append(p.In, b...)
	p.process()
	p.cond.Broadcast()
	return len(b), nil
}

func (p *FakePort) Close() error {
	p.Mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.Mu.Unlock()
	return nil
}

func (p *FakePort) Break(time.Duration) error {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.Breaks++
	p.resetLocked()
	return nil
}

func (p *FakePort) ResetInputBuffer() error {
	p.Mu.Lock()
	p.Out = nil
	p.Mu.Unlock()
	return nil
}

func (p *FakePort) resetLocked() {
	p.In, p.Out = nil, nil
	p.InRemex = false
	p.expectSeq, p.OOBSeq = 0, 0
	p.Sets = map[uint8][]Region{}
	p.Watchers = map[uint8]FakeWatcher{}
	p.AutoSave = 0
}

func (p *FakePort) hello(nonce []byte) []byte {
	h := make([]byte, 16)
	copy(h, nonce)
	h[4], h[5], h[6], h[7] = 1, 32, 16, p.AutoSave
	binary.LittleEndian.PutUint16(h[8:], 256)
	binary.LittleEndian.PutUint32(h[10:], 0x00011102)
	return h
}

func (p *FakePort) send(op, seq uint8, status Status, payload []byte) {
	p.Out = append(p.Out, op, seq, byte(status), byte(len(payload)), byte(len(payload)>>8))
	p.Out = append(p.Out, payload...)
}

// process consumes whole commands from p.In.
func (p *FakePort) process() {
	for {
		if p.Silent {
			p.In = nil
			return
		}
		if !p.InRemex {
			if len(p.In) < 512 {
				return
			}
			blk := p.In[:512]
			p.In = p.In[512:]
			rsp := make([]byte, 512)
			copy(rsp, "USBA")
			rsp[4] = opLegacyResponse
			switch {
			case blk[4] == opLegacyEscape && !p.NoRemex:
				p.Escapes++
				p.InRemex = true
				p.send(OpHello, 0xFF, StatusOK, p.hello(blk[8:12]))
				continue
			case blk[4] == opLegacyInfo:
				p.Infos++
				copy(rsp[16:], "rom.sfc")
				copy(rsp[260:], "1.11.2")
				copy(rsp[260+64:], "sd2snes Mk.III")
			default:
				rsp[5] = 1 // error
			}
			p.Out = append(p.Out, rsp...)
			continue
		}

		if len(p.In) < 4 {
			return
		}
		n := int(binary.LittleEndian.Uint16(p.In[2:]))
		if len(p.In) < 4+n {
			return
		}
		op, seq, pl := p.In[0], p.In[1], append([]byte(nil), p.In[4:4+n]...)
		p.In = p.In[4+n:]
		p.Requests[op]++

		if seq != p.expectSeq {
			p.expectSeq = seq + 1
			p.send(op&0x7F, seq, StatusBadSeq, []byte{p.expectSeq - 1})
			continue
		}
		p.expectSeq = seq + 1
		status, rsp := p.handle(op, pl)
		p.send(op&0x7F, seq, status, rsp)
		if op == OpExit && status == StatusOK {
			// the $00 response is the last Remex frame; keep it queued
			out := p.Out
			p.resetLocked()
			p.Out = out
			return
		}
	}
}

func (p *FakePort) handle(op uint8, pl []byte) (Status, []byte) {
	region := func(b []byte) Region {
		size := int(b[3])
		if size == 0 {
			size = 256
		}
		return Region{Addr: uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16, Size: size}
	}
	switch {
	case op == OpExit:
		return StatusOK, nil
	case op == OpHello:
		if len(pl) != 4 {
			return StatusBadLength, nil
		}
		return StatusOK, p.hello(pl)
	case op == OpAutoSave:
		if len(pl) != 1 {
			return StatusBadLength, nil
		}
		if pl[0] > 2 {
			return StatusBadArgument, nil
		}
		p.AutoSave = map[uint8]uint8{0: 2, 1: 3, 2: 1}[pl[0]]
		return StatusOK, []byte{p.AutoSave}
	case op == OpSyncSRAM:
		return StatusNotAvailable, nil
	case op == OpSetDefine:
		if len(pl) < 2 || len(pl) != 2+4*int(pl[1]) {
			return StatusBadLength, nil
		}
		if _, ok := p.Sets[pl[0]]; ok {
			return StatusIDInUse, nil
		}
		var rs []Region
		total := 0
		for i := 0; i < int(pl[1]); i++ {
			r := region(pl[2+4*i:])
			rs = append(rs, r)
			total += r.Size
		}
		p.Sets[pl[0]] = rs
		return StatusOK, []byte{byte(total), byte(total >> 8)}
	case op == OpSetFree:
		if _, ok := p.Sets[pl[0]]; !ok {
			return StatusIDNotFound, nil
		}
		delete(p.Sets, pl[0])
		return StatusOK, nil
	case op == OpRead:
		rs, ok := p.Sets[pl[0]]
		if !ok {
			return StatusIDNotFound, nil
		}
		return StatusOK, p.readRegions(rs)
	case op > OpRead && op <= OpRead|0x0F:
		count := int(op & 0x0F)
		if len(pl) != 4*count {
			return StatusBadLength, nil
		}
		var rs []Region
		for i := 0; i < count; i++ {
			r := region(pl[4*i:])
			if r.Addr+uint32(r.Size) > 1<<24 {
				return StatusBadAddress, nil
			}
			rs = append(rs, r)
		}
		return StatusOK, p.readRegions(rs)
	case op > OpWrite && op <= OpWrite|0x0F:
		for i := 0; i < int(op&0x0F); i++ {
			if len(pl) < 4 {
				return StatusBadLength, nil
			}
			r := region(pl)
			if len(pl) < 4+r.Size {
				return StatusBadLength, nil
			}
			copy(p.Mem[r.Addr:], pl[4:4+r.Size])
			pl = pl[4+r.Size:]
		}
		if len(pl) != 0 {
			return StatusBadLength, nil
		}
		return StatusOK, nil
	case op == OpWatchAdd:
		if len(pl) != 7 {
			return StatusBadLength, nil
		}
		if _, ok := p.Sets[pl[6]]; !ok {
			return StatusIDNotFound, nil
		}
		p.Watchers[pl[0]] = FakeWatcher{BAddr: uint32(pl[1]) | uint32(pl[2])<<8 | uint32(pl[3])<<16, K: pl[4], N: pl[5], Set: pl[6]}
		return StatusOK, nil
	case op == OpWatchDel:
		if _, ok := p.Watchers[pl[0]]; !ok {
			return StatusIDNotFound, nil
		}
		delete(p.Watchers, pl[0])
		return StatusOK, nil
	case op == OpWatchClear:
		p.Watchers = map[uint8]FakeWatcher{}
		return StatusOK, nil
	case op == OpCMDRead:
		addr := int(binary.LittleEndian.Uint16(pl))
		size := int(binary.LittleEndian.Uint16(pl[2:]))
		if size == 0 {
			return StatusBadArgument, nil
		}
		if addr < CMDStart || addr+size > CMDEnd {
			return StatusBadAddress, nil
		}
		return StatusOK, append([]byte(nil), p.Cmd[addr-CMDStart:addr-CMDStart+size]...)
	case op == OpCMDWrite:
		if len(pl) < 3 {
			return StatusBadLength, nil
		}
		addr := int(binary.LittleEndian.Uint16(pl))
		data := pl[2:]
		if addr < CMDStart || addr+len(data) > CMDEnd {
			return StatusBadAddress, nil
		}
		copy(p.Cmd[addr-CMDStart:], data)
		if addr <= CMDExe && addr+len(data) > CMDExe && p.Cmd[CMDExe-CMDStart] != 0 {
			// the routine runs at the next NMI and disarms itself
			p.ExeCodes = append(p.ExeCodes, append([]byte(nil), p.Cmd[CMDExe-CMDStart:]...))
			time.AfterFunc(time.Millisecond, func() {
				p.Mu.Lock()
				p.Cmd[CMDExe-CMDStart] = 0
				p.Mu.Unlock()
			})
		}
		return StatusOK, nil
	}
	return StatusBadOpcode, nil
}

func (p *FakePort) readRegions(rs []Region) []byte {
	var out []byte
	for _, r := range rs {
		out = append(out, p.Mem[r.Addr:r.Addr+uint32(r.Size)]...)
	}
	return out
}

// Fire sends a watcher event for wid as if its condition had just matched.
func (p *FakePort) Fire(wid uint8) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	w := p.Watchers[wid]
	b := p.Mem[w.BAddr]
	payload := append([]byte{wid, b, w.Skipped}, p.readRegions(p.Sets[w.Set])...)
	p.send(OpWatchEvent, p.OOBSeq, StatusOK, payload)
	p.OOBSeq++
	p.cond.Broadcast()
}

// serial.Port methods the fake does not model

func (p *FakePort) SetMode(*serial.Mode) error { return nil }
func (p *FakePort) Drain() error               { return nil }
func (p *FakePort) ResetOutputBuffer() error   { return nil }
func (p *FakePort) SetDTR(bool) error          { return nil }
func (p *FakePort) SetRTS(bool) error          { return nil }
func (p *FakePort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return &serial.ModemStatusBits{}, nil
}
