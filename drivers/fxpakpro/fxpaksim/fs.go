package fxpaksim

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"sort"
	"strings"
	"time"
)

// FatFs FRESULT values
const (
	frNoFile  = 4
	frNoPath  = 5
	frInvName = 6
	frDenied  = 7
	frExist   = 8

	frInvalidParameter = 19
)

// fileOffAt is where GET/PUT+EXT carry their offset (sd2snes+'s FILEOFF)
const fileOffAt = 248

// ClusterBytes and TotalClusters describe the simulated card.
const (
	ClusterBytes  = 32768
	TotalClusters = 1 << 20
)

type node struct {
	dir      bool
	data     []byte
	fdate    uint16
	ftime    uint16
	attr     uint8
	children map[string]*node
}

type filesystem struct {
	root *node
}

func newFilesystem() *filesystem {
	return &filesystem{root: &node{dir: true, attr: 0x10, children: map[string]*node{}}}
}

func fatTime(t time.Time) (fdate, ftime uint16) {
	return uint16((t.Year()-1980)<<9 | int(t.Month())<<5 | t.Day()),
		uint16(t.Hour()<<11 | t.Minute()<<5 | t.Second()/2)
}

func touch(n *node) { n.fdate, n.ftime = fatTime(time.Now()) }

// split turns "/a/b" into ["a", "b"]; "" and "/" are the root.
func split(p string) ([]string, uint8) {
	var comps []string
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			return nil, frInvName
		}
		comps = append(comps, c)
	}
	return comps, 0
}

func (fs *filesystem) lookup(p string) (*node, uint8) {
	comps, fr := split(p)
	if fr != 0 {
		return nil, fr
	}
	n := fs.root
	for i, c := range comps {
		if !n.dir {
			return nil, frNoPath
		}
		next := n.children[c]
		if next == nil {
			if i == len(comps)-1 {
				return nil, frNoFile
			}
			return nil, frNoPath
		}
		n = next
	}
	return n, 0
}

// parent returns the folder p is in and p's name.
func (fs *filesystem) parent(p string) (*node, string, uint8) {
	comps, fr := split(p)
	if fr != 0 {
		return nil, "", fr
	}
	if len(comps) == 0 {
		return nil, "", frInvName
	}
	n := fs.root
	for _, c := range comps[:len(comps)-1] {
		next := n.children[c]
		if next == nil || !next.dir {
			return nil, "", frNoPath
		}
		n = next
	}
	return n, comps[len(comps)-1], 0
}

// path reads the NUL-terminated path at off; ok is false if it is not
// terminated within the block.
func path(cmd []byte, off, max int) (string, bool) {
	b := cmd[off:min(len(cmd), off+max)]
	for i, c := range b {
		if c == 0 {
			return string(b[:i]), true
		}
	}
	return "", false
}

// WriteFile creates or replaces a file on the card, and its parent folders.
func (d *Device) WriteFile(p string, data []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	comps, fr := split(p)
	if fr != 0 || len(comps) == 0 {
		return errors.New("bad path")
	}
	n := d.fs.root
	for _, c := range comps[:len(comps)-1] {
		next := n.children[c]
		if next == nil {
			next = &node{dir: true, attr: 0x10, children: map[string]*node{}}
			n.children[c] = next
		}
		n = next
	}
	f := &node{data: append([]byte(nil), data...), attr: 0x20}
	touch(f)
	n.children[comps[len(comps)-1]] = f
	return nil
}

// ReadFile returns a file's contents.
func (d *Device) ReadFile(p string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, fr := d.fs.lookup(p)
	if fr != 0 || n.dir {
		return nil, errors.New("no such file")
	}
	return append([]byte(nil), n.data...), nil
}

// Exists reports whether p names a file or folder.
func (d *Device) Exists(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, fr := d.fs.lookup(p)
	return fr == 0
}

// Names lists a folder.
func (d *Device) Names(p string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, fr := d.fs.lookup(p)
	if fr != 0 || !n.dir {
		return nil
	}
	var l []string
	for k := range n.children {
		l = append(l, k)
	}
	sort.Strings(l)
	return l
}

// Stat returns a file's date, time and attributes.
func (d *Device) Stat(p string) (fdate, ftime uint16, attr uint8, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, fr := d.fs.lookup(p)
	if fr != 0 {
		return 0, 0, 0, false
	}
	return n.fdate, n.ftime, n.attr, true
}

func (c *conn) getFile(cmd []byte) error {
	d := c.d
	p, _ := path(cmd, 256, 256)
	ext := cmd[6]&flagEXT != 0
	d.mu.Lock()
	n, fr := d.fs.lookup(p)
	if fr == 0 && n.dir {
		fr = frNoFile
	}
	var data []byte
	st := fr
	if fr == 0 {
		data = n.data
		if ext {
			off := binary.BigEndian.Uint32(cmd[fileOffAt : fileOffAt+4])
			length := binary.BigEndian.Uint32(cmd[252:256])
			if off > uint32(len(data)) {
				st = frInvalidParameter
				data = nil
			} else {
				data = data[off:]
				if length != 0 && length < uint32(len(data)) {
					data = data[:length]
				}
			}
		}
		data = append([]byte(nil), data...)
	}
	d.mu.Unlock()

	r := response(st)
	binary.BigEndian.PutUint32(r[252:], uint32(len(data)))
	if err := c.send(r); err != nil {
		return err
	}
	if st != 0 {
		return nil
	}
	return c.sendBlocks(data, blockSize(cmd[6]))
}

func (c *conn) putFile(cmd []byte) error {
	d := c.d
	p, _ := path(cmd, 256, 256)
	ext := cmd[6]&flagEXT != 0
	size := int(binary.BigEndian.Uint32(cmd[252:256]))
	off := 0
	if ext {
		off = int(binary.BigEndian.Uint32(cmd[fileOffAt : fileOffAt+4]))
	}

	d.mu.Lock()
	var f *node
	parent, name, st := d.fs.parent(p)
	if st == 0 {
		f = parent.children[name]
		switch {
		case f != nil && f.dir:
			st = frDenied
		case f != nil && f.attr&1 != 0:
			st = frDenied
		case f == nil && off > 0:
			st = frInvalidParameter
		case f != nil && off > len(f.data):
			st = frInvalidParameter
		case f == nil:
			f = &node{attr: 0x20}
			parent.children[name] = f
		case !ext:
			f.data = nil
		}
	}
	d.mu.Unlock()

	if err := c.send(response(st)); err != nil {
		return err
	}
	data, err := c.readBlocks(size, blockSize(cmd[6]))
	if err != nil {
		return err
	}
	if st != 0 {
		// discarded (section 6.2)
		return nil
	}
	d.mu.Lock()
	if need := off + len(data); need > len(f.data) {
		f.data = append(f.data, make([]byte, need-len(f.data))...)
	}
	copy(f.data[off:], data)
	touch(f)
	d.mu.Unlock()
	return nil
}

// LS file-info flags (command byte 7), as firmware v1.12.0
const (
	lsFlagSize = 1 << iota
	lsFlagDate
	lsFlagTime
	lsFlagAttr
)

// listCommand serves LS as the firmware does: a response whose size is 1,
// then blocks of entries (type byte, the fields byte 7 asks for, the
// NUL-terminated name). An entry that does not fit is preceded by 2, which
// ends the block; 0xFF ends the listing. A failed listing still sends one
// block holding 0xFF.
func (c *conn) listCommand(cmd []byte) error {
	d := c.d
	p, _ := path(cmd, 256, 256)
	var flags uint8
	if d.LSFileInfo {
		flags = cmd[7]
	}
	bs := blockSize(cmd[6])

	d.mu.Lock()
	n, fr := d.fs.lookup(p)
	if fr == 0 && !n.dir {
		fr = frNoPath
	}
	var entries [][]byte
	if fr == 0 {
		names := make([]string, 0, len(n.children))
		for k := range n.children {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			ch := n.children[name]
			e := []byte{1}
			if ch.dir {
				e[0] = 0
			}
			if flags&lsFlagSize != 0 {
				e = binary.LittleEndian.AppendUint32(e, uint32(len(ch.data)))
			}
			if flags&lsFlagDate != 0 {
				e = binary.LittleEndian.AppendUint16(e, ch.fdate)
			}
			if flags&lsFlagTime != 0 {
				e = binary.LittleEndian.AppendUint16(e, ch.ftime)
			}
			if flags&lsFlagAttr != 0 {
				e = append(e, ch.attr)
			}
			e = append(append(e, name...), 0)
			entries = append(entries, e)
		}
	}
	d.mu.Unlock()

	r := response(fr)
	binary.BigEndian.PutUint32(r[252:], 1)
	if err := c.send(r); err != nil {
		return err
	}

	var out []byte
	block := make([]byte, 0, bs)
	for _, e := range entries {
		if len(block) == bs {
			out, block = append(out, block...), block[:0]
		}
		if len(block)+len(e) > bs {
			block = append(block, 2)
			out = append(out, block...)
			out = append(out, make([]byte, bs-len(block))...)
			block = block[:0]
		}
		block = append(block, e...)
	}
	if len(block) == bs {
		out, block = append(out, block...), block[:0]
	}
	block = append(block, 0xFF)
	out = append(out, block...)
	return c.sendBlocks(out, bs)
}

func (c *conn) fsCommand(cmd []byte) error {
	d := c.d
	op, flags := cmd[4], cmd[6]
	p, ok := path(cmd, 256, 256)
	r := response(stOK)
	if !ok {
		r[5] = stBadArgument
		return c.send(r)
	}

	d.mu.Lock()
	defer func() { d.mu.Unlock() }()
	fs := d.fs
	switch op {
	case opMKDIR:
		parent, name, fr := fs.parent(p)
		if fr == 0 && parent.children[name] != nil {
			fr = frExist
		}
		if fr == 0 {
			n := &node{dir: true, attr: 0x10, children: map[string]*node{}}
			touch(n)
			parent.children[name] = n
		}
		r[5] = fr

	case opRM:
		parent, name, fr := fs.parent(p)
		if fr == 0 {
			n := parent.children[name]
			switch {
			case n == nil:
				fr = frNoFile
			case n.dir && len(n.children) > 0, n.attr&1 != 0:
				fr = frDenied
			default:
				delete(parent.children, name)
			}
		}
		r[5] = fr

	case opMV:
		r[5] = fs.move(cmd, p, flags&flagEXT != 0)

	case opSTAT:
		if comps, _ := split(p); len(comps) == 0 {
			r[14] = 0x10
		} else {
			n, fr := fs.lookup(p)
			if fr != 0 {
				r[5] = fr
				break
			}
			if !n.dir {
				binary.BigEndian.PutUint32(r[6:], uint32(len(n.data)))
			}
			binary.BigEndian.PutUint16(r[10:], n.fdate)
			binary.BigEndian.PutUint16(r[12:], n.ftime)
			r[14] = n.attr
		}
		if flags&flagEXT != 0 {
			binary.BigEndian.PutUint32(r[16:], ClusterBytes)
			binary.BigEndian.PutUint32(r[20:], TotalClusters)
			binary.BigEndian.PutUint32(r[24:], TotalClusters-fs.usedClusters(fs.root))
		}

	case opTRUNCATE:
		size := binary.BigEndian.Uint32(cmd[252:256])
		n, fr := fs.lookup(p)
		if fr == 0 && n.dir {
			fr = frNoFile
		}
		switch {
		case fr != 0:
			r[5] = fr
		case n.attr&1 != 0:
			r[5] = frDenied
		case size > uint32(len(n.data)):
			r[5] = stBadArgument
		default:
			n.data = n.data[:size]
			touch(n)
		}

	case opSETINFO:
		sf, attr, mask := cmd[8], cmd[13], cmd[14]
		n, fr := fs.lookup(p)
		switch {
		case sf&^3 != 0 || mask&^0x27 != 0:
			r[5] = stBadArgument
		case fr != 0:
			r[5] = fr
		default:
			if sf&1 != 0 {
				n.fdate = binary.BigEndian.Uint16(cmd[9:11])
				n.ftime = binary.BigEndian.Uint16(cmd[11:13])
			}
			if sf&2 != 0 {
				n.attr = n.attr&^mask | attr&mask
			}
		}
	}
	return c.send(r)
}

func (fs *filesystem) move(cmd []byte, src string, ext bool) uint8 {
	sp, sname, fr := fs.parent(src)
	if fr != 0 {
		return fr
	}
	n := sp.children[sname]
	if n == nil {
		return frNoFile
	}
	var dp *node
	var dname string
	replace := false
	if ext {
		if cmd[7]&^1 != 0 {
			return stBadArgument
		}
		replace = cmd[7]&1 != 0
		dst, ok := path(cmd, 8, 244)
		if !ok {
			return stBadArgument
		}
		if dp, dname, fr = fs.parent(dst); fr != 0 {
			return fr
		}
	} else {
		name, _ := path(cmd, 8, 248)
		dp, dname = sp, name
	}
	if existing := dp.children[dname]; existing != nil {
		if existing == n || !replace || existing.dir {
			return frExist
		}
		delete(dp.children, dname)
	}
	delete(sp.children, sname)
	dp.children[dname] = n
	return 0
}

func (fs *filesystem) usedClusters(n *node) (c uint32) {
	if !n.dir {
		return uint32((len(n.data) + ClusterBytes - 1) / ClusterBytes)
	}
	for _, ch := range n.children {
		c += fs.usedClusters(ch)
	}
	return
}

// crcCommand is $10 CRC: the sizes and CRC-32s of up to 16 files, with a
// resume point when CRCBudget bytes are hashed (sd2snes+'s layout).
func (c *conn) crcCommand(cmd []byte) error {
	d := c.d
	r := response(stOK)
	off := binary.BigEndian.Uint32(cmd[8:12])
	reg := uint32(0xFFFFFFFF)
	if off != 0 {
		reg = binary.BigEndian.Uint32(cmd[12:16])
	}
	length := binary.BigEndian.Uint32(cmd[252:256])
	budget := CRCBudget

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.CRCBusy {
		return c.send(response(2))
	}
	key := d.CRCKeyMode && cmd[16] == 1
	if key {
		off, reg, length = 0, 0xFFFFFFFF, 0
	}
	rest := cmd[256:512]
	n := 0
	for n < 16 {
		z := 0
		for z < len(rest) && rest[z] != 0 {
			z++
		}
		if z == 0 || z == len(rest) {
			break
		}
		if n > 0 && budget <= 0 {
			break
		}
		p := string(rest[:z])
		e := r[16+12*n : 28+12*n]
		st := byte(1)
		if f, fr := d.fs.lookup(p); key && strings.HasPrefix(p, "/") && fr == 0 && !f.dir {
			// sd2snes+'s quick key, whole in this command
			hdr, body := romBody(p, f.data)
			k := crc32.ChecksumIEEE(body[:min(len(body), keySpan)])
			if len(body) > keyAt2 {
				k = crc32.Update(k, crc32.IEEETable, body[keyAt2:min(len(body), keyAt2+keySpan)])
			}
			st = 0
			e[1], e[2] = 1, hdr
			binary.BigEndian.PutUint32(e[4:], uint32(len(body)))
			binary.BigEndian.PutUint32(e[8:], k)
		} else if !key && strings.HasPrefix(p, "/") && fr == 0 && !f.dir {
			size := uint32(len(f.data))
			stop := size
			if n == 0 && length != 0 && off <= size && length < size-off {
				stop = off + length
			}
			st = 0
			if off > size {
				st = 2
			}
			for st == 0 && off < stop {
				if budget <= 0 {
					r[7] = 1
					binary.BigEndian.PutUint32(r[8:], off)
					binary.BigEndian.PutUint32(r[12:], reg)
					break
				}
				k := min(stop-off, uint32(budget))
				// the register is zlib's before the final inversion
				reg = ^crc32.Update(^reg, crc32.IEEETable, f.data[off:off+k])
				off += k
				budget -= int(k)
			}
			if r[7] == 1 {
				break
			}
			if st == 0 {
				binary.BigEndian.PutUint32(e[4:], size)
				binary.BigEndian.PutUint32(e[8:], ^reg)
			}
		}
		e[0] = st
		if key {
			e[1] = 1
		}
		n++
		rest = rest[z+1:]
		off, reg = 0, 0xFFFFFFFF
	}
	r[6] = byte(n)
	return c.send(r)
}

// sd2snes+'s quick key (its romidx_fmt.h): the body's [0, keySpan) and
// [keyAt2, keyAt2+keySpan), each cut at the body's end.
const (
	keySpan = 65536
	keyAt2  = 131072
)

// romBody is sd2snes+'s rom_body_span without .sfrom containers: the header
// kind and the file without it.
func romBody(p string, data []byte) (hdr byte, body []byte) {
	ext := ""
	if i := strings.LastIndexByte(p, '.'); i >= 0 {
		ext = strings.ToLower(p[i:])
	}
	switch {
	case len(data) >= 16 && (ext == ".nes" && bytes.HasPrefix(data, []byte("NES\x1a"))) ||
		(ext == ".fds" && bytes.HasPrefix(data, []byte("FDS\x1a"))):
		return 2, data[16:]
	case len(data)%1024 == 512:
		return 1, data[512:]
	}
	return 0, data
}
