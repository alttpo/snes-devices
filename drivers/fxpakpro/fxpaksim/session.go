package fxpaksim

import "encoding/binary"

const (
	recEvent    = 0x01
	recEnd      = 0x02
	recGet      = 0x03
	recPut      = 0x04
	recRejected = 0x05
)

type region struct {
	addr uint32
	size int
}

func parseRegion(b []byte) region {
	size := int(b[0])
	if size == 0 {
		size = 256
	}
	return region{addr: uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), size: size}
}

type watcher struct {
	bSpace  uint8 // spaceSNES or spaceCMD
	bAddr   uint32
	rSpace  uint8 // the regions' space
	mask    uint8
	n       uint8
	regions []region
	last    uint8
	skipped uint8
}

func (w *watcher) matches(v uint8) bool { return v&w.mask == w.n }

type session struct {
	packed   bool
	B        int
	watchers []*watcher
}

// WatchSession reports whether a watch session is open, and its watchers'
// counter addresses and region counts. A counter in the CMD space is
// reported as $01xxxxxx, the driver's FxPakPro address.
func (d *Device) WatchSession() (open bool, counters []uint32, regions []int) {
	d.mu.Lock()
	c := d.conn
	d.mu.Unlock()
	if c == nil {
		return
	}
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.sess == nil {
		return
	}
	for _, w := range c.sess.watchers {
		a := w.bAddr
		if w.bSpace == spaceCMD {
			a |= 0x01_000000
		}
		counters = append(counters, a)
		regions = append(regions, len(w.regions))
	}
	return true, counters, regions
}

func (c *conn) endSession() {
	c.smu.Lock()
	c.sess = nil
	c.smu.Unlock()
}

// sendRecord sends a record in the session's framing. The caller holds smu.
func (c *conn) sendRecord(s *session, rec []byte) error {
	if s.packed {
		return c.send(rec)
	}
	return c.sendBlocks(rec, s.B)
}

func (c *conn) watch(cmd []byte) error {
	d := c.d
	W := int(cmd[7])
	N := int(binary.BigEndian.Uint16(cmd[8:10]))
	stream := cmd
	if L := 10 + 8*W + 4*N; L > 512 {
		rest, err := c.readBlocks(L-512, blockSize(cmd[6]))
		if err != nil {
			return err
		}
		stream = append(append([]byte(nil), cmd...), rest...)
	}

	bad := func() error { return c.send(response(stBadArgument)) }
	if cmd[5] != spaceSNES || W > MaxWatchers || N > MaxRegions || cmd[6]&flagNORESP != 0 {
		return bad()
	}
	s := &session{packed: cmd[6]&flagEXT != 0, B: blockSize(cmd[6])}
	p := 10 + 8*W
	sum := 0
	for i := 0; i < W; i++ {
		// b_space, b_addr u24, k, n, r_space, R
		e := stream[10+8*i:]
		k, n, R := e[4], e[5], int(e[7])
		if k > 8 || int(n) >= 1<<k {
			return bad()
		}
		w := &watcher{
			bSpace: e[0],
			bAddr:  uint32(e[1])<<16 | uint32(e[2])<<8 | uint32(e[3]),
			rSpace: e[6],
			mask:   uint8(1<<k - 1),
			n:      n,
		}
		if (w.bSpace != spaceSNES && w.bSpace != spaceCMD) || !inSpace(w.bSpace, region{addr: w.bAddr, size: 1}) ||
			(w.rSpace != spaceSNES && w.rSpace != spaceCMD) {
			return bad()
		}
		sum += R
		if sum > N {
			return bad()
		}
		for j := 0; j < R; j++ {
			r := parseRegion(stream[p:])
			p += 4
			if !inSpace(w.rSpace, r) {
				return bad()
			}
			w.regions = append(w.regions, r)
		}
		s.watchers = append(s.watchers, w)
	}
	if sum != N {
		return bad()
	}

	c.smu.Lock()
	defer c.smu.Unlock()
	d.mu.Lock()
	for _, w := range s.watchers {
		w.last = d.space(w.bSpace)[w.bAddr]
	}
	d.stats.Sessions++
	d.mu.Unlock()
	if err := c.send(response(stOK)); err != nil {
		return err
	}
	c.sess = s
	return nil
}

// evaluate runs the watchers once (section 5.1).
func (c *conn) evaluate() {
	c.smu.Lock()
	defer c.smu.Unlock()
	s := c.sess
	if s == nil {
		return
	}
	d := c.d
	for i, w := range s.watchers {
		d.mu.Lock()
		b := d.space(w.bSpace)[w.bAddr]
		d.mu.Unlock()
		if b == w.last {
			continue
		}
		for v := w.last + 1; v != b; v++ {
			if w.matches(v) {
				if w.skipped < 255 {
					w.skipped++
				}
				d.mu.Lock()
				d.stats.Skips++
				d.mu.Unlock()
			}
		}
		w.last = b
		if !w.matches(b) {
			continue
		}
		rec := []byte{recEvent, byte(i), b, w.skipped}
		d.mu.Lock()
		for _, r := range w.regions {
			rec = append(rec, d.space(w.rSpace)[r.addr:r.addr+uint32(r.size)]...)
		}
		d.stats.Events++
		d.mu.Unlock()
		w.skipped = 0
		if c.sendRecord(s, rec) != nil {
			return
		}
	}
}

// sessionCommand handles a command inside a session (section 5.7).
func (c *conn) sessionCommand(cmd []byte) error {
	d := c.d
	op, sp, flags := cmd[4], cmd[5], cmd[6]
	limit := 126
	if len(cmd) == 64 {
		limit = 14
	}
	switch op {
	case opWATCH_GET:
		count := int(cmd[7])
		st := uint8(stOK)
		var regions []region
		if count < 1 || count > limit || (sp != spaceSNES && sp != spaceCMD) {
			st = stBadArgument
		} else {
			for i := 0; i < count; i++ {
				r := parseRegion(cmd[8+4*i:])
				if !inSpace(sp, r) {
					st = stBadArgument
				}
				regions = append(regions, r)
			}
		}
		c.smu.Lock()
		defer c.smu.Unlock()
		rec := []byte{recGet, st, 0, 0}
		if st == stOK {
			d.mu.Lock()
			for _, r := range regions {
				rec = append(rec, d.space(sp)[r.addr:r.addr+uint32(r.size)]...)
			}
			d.mu.Unlock()
		}
		return c.sendRecord(c.sess, rec)

	case opWATCH_PUT:
		count := int(cmd[7])
		st := uint8(stOK)
		var regions []region
		total := 0
		if count < 1 || count > limit {
			st = stBadArgument
		} else {
			for i := 0; i < count; i++ {
				r := parseRegion(cmd[8+4*i:])
				if !inSpace(sp, r) {
					st = stBadArgument
				}
				regions = append(regions, r)
				total += r.size
			}
			if sp != spaceSNES && sp != spaceCMD {
				st = stBadArgument
			}
		}
		var data []byte
		if st == stOK || count >= 1 && count <= limit {
			inline := cmd[min(len(cmd), 8+4*count):]
			data = append([]byte(nil), inline[:min(len(inline), total)]...)
			if rest := total - len(data); rest > 0 {
				more, err := c.readBlocks(rest, blockSize(flags))
				if err != nil {
					return err
				}
				data = append(data, more...)
			}
		}
		if st == stOK {
			d.mu.Lock()
			for _, r := range regions {
				copy(d.space(sp)[r.addr:], data[:r.size])
				data = data[r.size:]
			}
			d.mu.Unlock()
		}
		c.smu.Lock()
		defer c.smu.Unlock()
		return c.sendRecord(c.sess, []byte{recPut, st, 0, 0})

	case opWATCH_END:
		c.smu.Lock()
		defer c.smu.Unlock()
		err := c.sendRecord(c.sess, []byte{recEnd, 0, 0, 0})
		c.sess = nil
		return err
	}
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.sendRecord(c.sess, []byte{recRejected, op, stRejected, 0})
}

func inSpace(sp uint8, r region) bool {
	if sp == spaceCMD {
		return r.addr+uint32(r.size) <= 1<<16
	}
	return r.addr+uint32(r.size) <= 1<<24
}
