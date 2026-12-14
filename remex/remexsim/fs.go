package remexsim

// The filesystem opcodes $60-$6F (REMEX.md section 10), on an in-memory card
// that follows FAT's rules: case-insensitive names that keep the case they were
// created with, 4 GiB - 1 file sizes, FAT dates and times, attributes, free
// space in clusters, and FatFs's _FS_LOCK rules among open handles.

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"time"

	"github.com/alttpo/snes-devices/remex/remexpath"
)

const (
	opFSInfo     = 0x60
	opFSFree     = 0x61
	opFSStat     = 0x62
	opFSMkdir    = 0x63
	opFSRemove   = 0x64
	opFSRename   = 0x65
	opFSSetInfo  = 0x66
	opFSCloseAll = 0x67
	opFSOpen     = 0x68
	opFSClose    = 0x69
	opFSRead     = 0x6A
	opFSWrite    = 0x6B
	opFSTrunc    = 0x6C
	opFSCRC      = 0x6D
	opFSOpenDir  = 0x6E
	opFSReadDir  = 0x6F

	// hello features bit 0
	FeatureFilesystem = 1

	// ClusterSize is the card's cluster size, in bytes.
	ClusterSize = 32 << 10

	// the longest entry record: 12 + 255 characters of up to 3 UTF-8 bytes
	maxRecord = 12 + 3*remexpath.MaxComponent

	attrReadOnly = 0x01
	attrHidden   = 0x02
	attrSystem   = 0x04
	attrDir      = 0x10
	attrArchive  = 0x20
)

// FRESULT values (section 10.2)
const (
	FRDiskErr          = 1
	FRIntErr           = 2
	FRNotReady         = 3
	FRNoFile           = 4
	FRNoPath           = 5
	FRInvalidName      = 6
	FRDenied           = 7
	FRExist            = 8
	FRInvalidObject    = 9
	FRWriteProtected   = 10
	FRNoFilesystem     = 13
	FRLocked           = 16
	FRTooManyOpenFiles = 18
)

// FSLimits are the limits $60 reports.
type FSLimits struct {
	MaxHandles uint8
	MaxFiles   uint8
	MaxDirs    uint8
	MaxPath    uint16
	MaxIO      uint16
	MaxCRC     uint32
}

// DefaultFSLimits are the planned limits of the first firmware.
var DefaultFSLimits = FSLimits{MaxHandles: 8, MaxFiles: 2, MaxDirs: 2, MaxPath: 255, MaxIO: 4096, MaxCRC: 65536}

type fsNode struct {
	name     string
	dir      bool
	data     []byte
	children []*fsNode // in the order they are stored
	parent   *fsNode
	attr     uint8
	fdate    uint16
	ftime    uint16

	// open handles: readers (and open folders), and writers
	readers, writers int
}

func (n *fsNode) child(name string) *fsNode {
	for _, c := range n.children {
		if remexpath.EqualFold(c.name, name) {
			return c
		}
	}
	return nil
}

func (n *fsNode) unlink() {
	p := n.parent
	for i, c := range p.children {
		if c == n {
			p.children = append(p.children[:i:i], p.children[i+1:]...)
			break
		}
	}
	n.parent = nil
}

func (n *fsNode) record() []byte {
	b := make([]byte, 12, 12+len(n.name))
	if !n.dir {
		binary.LittleEndian.PutUint32(b, uint32(len(n.data)))
	}
	binary.LittleEndian.PutUint16(b[4:], n.fdate)
	binary.LittleEndian.PutUint16(b[6:], n.ftime)
	b[8] = n.attr
	binary.LittleEndian.PutUint16(b[10:], uint16(len(n.name)))
	return append(b, n.name...)
}

type fsHandle struct {
	node    *fsNode
	dir     bool
	mode    uint8
	written bool
	list    []*fsNode // a folder's entries when it was opened
}

type filesystem struct {
	enabled  bool
	mounted  bool
	msu      bool
	limits   FSLimits
	capacity uint64
	root     *fsNode
	handles  []*fsHandle
	now      func() time.Time
}

func newFilesystem() *filesystem {
	return &filesystem{
		enabled:  true,
		mounted:  true,
		limits:   DefaultFSLimits,
		capacity: 4 << 30,
		root:     &fsNode{dir: true, attr: attrDir},
		handles:  make([]*fsHandle, DefaultFSLimits.MaxHandles),
		now:      time.Now,
	}
}

// fatTime is t as a FAT date and time.
func fatTime(t time.Time) (fdate, ftime uint16) {
	if t.Year() < 1980 || t.Year() > 2107 {
		return 0, 0
	}
	fdate = uint16(t.Year()-1980)<<9 | uint16(t.Month())<<5 | uint16(t.Day())
	ftime = uint16(t.Hour())<<11 | uint16(t.Minute())<<5 | uint16(t.Second()/2)
	return
}

func (fs *filesystem) touch(n *fsNode) {
	n.fdate, n.ftime = fatTime(fs.now())
}

// closeAll closes every handle, as a session reset does.
func (fs *filesystem) closeAll() {
	for id := range fs.handles {
		fs.close(uint8(id))
	}
}

func (fs *filesystem) close(id uint8) {
	h := fs.handles[id]
	if h == nil {
		return
	}
	fs.handles[id] = nil
	if h.mode&2 != 0 {
		h.node.writers--
		if h.written {
			fs.touch(h.node)
			h.node.attr |= attrArchive
		}
	} else {
		h.node.readers--
	}
}

func (fs *filesystem) openCount(dir bool) (n int) {
	for _, h := range fs.handles {
		if h != nil && h.dir == dir {
			n++
		}
	}
	return
}

func (fs *filesystem) clusters(size int) uint64 {
	return (uint64(size) + ClusterSize - 1) / ClusterSize
}

func (fs *filesystem) usedClusters(n *fsNode) (c uint64) {
	if !n.dir {
		return fs.clusters(len(n.data))
	}
	for _, ch := range n.children {
		c += fs.usedClusters(ch)
	}
	return
}

func (fs *filesystem) freeClusters() uint64 {
	total := fs.capacity / ClusterSize
	used := fs.usedClusters(fs.root)
	if used >= total {
		return 0
	}
	return total - used
}

// fsErr is a failed request: a status, and its payload.
type fsErr struct {
	st      status
	payload []byte
}

func ioErr(fr uint8) *fsErr { return &fsErr{statusIOError, []byte{fr}} }

var errFS = errors.New("fs")

// lookup resolves a path's components to a node.
func (fs *filesystem) lookup(comps []string) (*fsNode, *fsErr) {
	n := fs.root
	for i, c := range comps {
		next := n.child(c)
		if next == nil {
			if i == len(comps)-1 {
				return nil, ioErr(FRNoFile)
			}
			return nil, ioErr(FRNoPath)
		}
		if i < len(comps)-1 && !next.dir {
			return nil, ioErr(FRNoPath)
		}
		n = next
	}
	return n, nil
}

// parent resolves the folder that holds the last component.
func (fs *filesystem) parent(comps []string) (*fsNode, *fsErr) {
	p, err := fs.lookup(comps[:len(comps)-1])
	if err != nil {
		return nil, ioErr(FRNoPath)
	}
	if !p.dir {
		return nil, ioErr(FRNoPath)
	}
	return p, nil
}

// request is a filesystem request's payload, read field by field.
type request struct {
	pl  []byte
	bad bool
}

func (r *request) u8() uint8 {
	if len(r.pl) < 1 {
		r.bad = true
		return 0
	}
	v := r.pl[0]
	r.pl = r.pl[1:]
	return v
}

func (r *request) u16() uint16 {
	if len(r.pl) < 2 {
		r.bad = true
		r.pl = nil
		return 0
	}
	v := binary.LittleEndian.Uint16(r.pl)
	r.pl = r.pl[2:]
	return v
}

func (r *request) u32() uint32 {
	if len(r.pl) < 4 {
		r.bad = true
		r.pl = nil
		return 0
	}
	v := binary.LittleEndian.Uint32(r.pl)
	r.pl = r.pl[4:]
	return v
}

func (r *request) path() string {
	n := int(r.u16())
	if r.bad || len(r.pl) < n {
		r.bad = true
		r.pl = nil
		return ""
	}
	p := string(r.pl[:n])
	r.pl = r.pl[n:]
	return p
}

// end reports whether the payload was exactly the fields read.
func (r *request) end() bool { return !r.bad && len(r.pl) == 0 }

func (fs *filesystem) checkPath(p string, rootOK bool) ([]string, *fsErr) {
	comps, err := remexpath.Check(p, int(fs.limits.MaxPath))
	if err != nil || (comps == nil && !rootOK) {
		return nil, &fsErr{st: statusBadPath}
	}
	return comps, nil
}

func ok(payload ...byte) (status, []byte) { return statusOK, payload }

// fail answers with e, or OK if e is nil.
func fail(e *fsErr) (status, []byte) {
	if e == nil {
		return statusOK, nil
	}
	return e.st, e.payload
}

// handle serves opcodes $60-$6F.
func (fs *filesystem) handle(op uint8, pl []byte) (status, []byte) {
	r := &request{pl: pl}

	// parse, and check the length (section 10.1)
	var (
		id, flags, mode, attr, mask uint8
		fdate, ftime, count         uint16
		off, size, crcIn            uint32
		p, p2                       string
		data                        []byte
	)
	switch op {
	case opFSInfo, opFSFree, opFSCloseAll:
	case opFSStat, opFSRemove:
		p = r.path()
	case opFSMkdir:
		flags, p = r.u8(), r.path()
	case opFSRename:
		flags, p, p2 = r.u8(), r.path(), r.path()
	case opFSSetInfo:
		flags, fdate, ftime, attr, mask, p = r.u8(), r.u16(), r.u16(), r.u8(), r.u8(), r.path()
	case opFSOpen:
		id, mode, p = r.u8(), r.u8(), r.path()
	case opFSClose:
		id = r.u8()
	case opFSRead:
		id, off, count = r.u8(), r.u32(), r.u16()
	case opFSWrite:
		id, flags, off = r.u8(), r.u8(), r.u32()
		data, r.pl = r.pl, nil
		if len(data) < 1 || len(data) > int(fs.limits.MaxIO) {
			r.bad = true
		}
	case opFSTrunc:
		id, size = r.u8(), r.u32()
	case opFSCRC:
		id, off, size, crcIn = r.u8(), r.u32(), r.u32(), r.u32()
	case opFSOpenDir:
		id, p = r.u8(), r.path()
	case opFSReadDir:
		id, count = r.u8(), r.u16()
	default:
		return statusBadOpcode, nil
	}
	if !r.end() {
		return statusBadLength, nil
	}

	// availability (section 10.1)
	if !fs.enabled {
		return statusNotAvailable, nil
	}
	if op != opFSInfo && op != opFSCloseAll && op != opFSClose {
		if !fs.mounted {
			return statusNotAvailable, nil
		}
		if fs.msu {
			return statusBusy, nil
		}
	}

	switch op {
	case opFSInfo:
		b := make([]byte, 12)
		b[0], b[1], b[2] = fs.limits.MaxHandles, fs.limits.MaxFiles, fs.limits.MaxDirs
		if fs.mounted {
			b[3] |= 1
		}
		if fs.msu {
			b[3] |= 2
		}
		binary.LittleEndian.PutUint16(b[4:], fs.limits.MaxPath)
		binary.LittleEndian.PutUint16(b[6:], fs.limits.MaxIO)
		binary.LittleEndian.PutUint32(b[8:], fs.limits.MaxCRC)
		return ok(b...)

	case opFSFree:
		b := make([]byte, 12)
		binary.LittleEndian.PutUint32(b, ClusterSize)
		binary.LittleEndian.PutUint32(b[4:], uint32(min(fs.capacity/ClusterSize, 0xFFFFFFFF)))
		binary.LittleEndian.PutUint32(b[8:], uint32(min(fs.freeClusters(), 0xFFFFFFFF)))
		return ok(b...)

	case opFSStat:
		comps, e := fs.checkPath(p, true)
		if e != nil {
			return fail(e)
		}
		if comps == nil {
			return ok((&fsNode{dir: true, attr: attrDir}).record()...)
		}
		n, e := fs.lookup(comps)
		if e != nil {
			return fail(e)
		}
		return ok(n.record()...)

	case opFSMkdir:
		comps, e := fs.checkPath(p, false)
		if e != nil {
			return fail(e)
		}
		if flags&^3 != 0 {
			return statusBadArgument, nil
		}
		return fail(fs.mkdir(comps, flags&1 != 0, flags&2 != 0))

	case opFSRemove:
		comps, e := fs.checkPath(p, false)
		if e != nil {
			return fail(e)
		}
		n, e := fs.lookup(comps)
		if e != nil {
			return fail(e)
		}
		switch {
		case n.readers > 0 || n.writers > 0:
			return fail(ioErr(FRLocked))
		case n.attr&attrReadOnly != 0, n.dir && len(n.children) > 0:
			return fail(ioErr(FRDenied))
		}
		n.unlink()
		return ok()

	case opFSRename:
		src, e := fs.checkPath(p, false)
		if e != nil {
			return fail(e)
		}
		dst, e := fs.checkPath(p2, false)
		if e != nil {
			return fail(e)
		}
		if flags&^1 != 0 {
			return statusBadArgument, nil
		}
		if remexpath.HasPrefixFold(p2, p) && len(p2) > len(p) {
			// into itself or one of its own subfolders
			return statusBadPath, nil
		}
		return fail(fs.rename(src, dst, flags&1 != 0))

	case opFSSetInfo:
		comps, e := fs.checkPath(p, false)
		if e != nil {
			return fail(e)
		}
		if flags&^3 != 0 || mask&^(attrReadOnly|attrHidden|attrSystem|attrArchive) != 0 {
			return statusBadArgument, nil
		}
		n, e := fs.lookup(comps)
		if e != nil {
			return fail(e)
		}
		if flags&1 != 0 {
			n.fdate, n.ftime = fdate, ftime
		}
		if flags&2 != 0 {
			n.attr = n.attr&^mask | attr&mask
		}
		return ok()

	case opFSCloseAll:
		fs.closeAll()
		return ok()

	case opFSOpen:
		if st := fs.newID(id, false); st != statusOK {
			return st, nil
		}
		comps, e := fs.checkPath(p, false)
		if e != nil {
			return fail(e)
		}
		disp := mode >> 2 & 3
		if mode&0xF0 != 0 || mode&3 == 0 || (disp != 0 && mode&2 == 0) {
			return statusBadArgument, nil
		}
		n, e := fs.open(comps, mode)
		if e != nil {
			return fail(e)
		}
		fs.handles[id] = &fsHandle{node: n, mode: mode}
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(len(n.data)))
		return ok(b...)

	case opFSClose:
		if id >= fs.limits.MaxHandles {
			return statusIDRange, nil
		}
		if fs.handles[id] == nil {
			return statusIDNotFound, nil
		}
		fs.close(id)
		return ok()

	case opFSRead:
		h, st := fs.file(id, 1)
		if st != statusOK {
			return st, nil
		}
		if count == 0 || count > fs.limits.MaxIO {
			return statusBadArgument, nil
		}
		d := h.node.data
		if int64(off) >= int64(len(d)) {
			return ok()
		}
		return ok(d[off:min(len(d), int(off)+int(count))]...)

	case opFSWrite:
		h, st := fs.file(id, 2)
		if st != statusOK {
			return st, nil
		}
		if flags&^1 != 0 || int64(off) > int64(len(h.node.data)) || uint64(off)+uint64(len(data)) > 0xFFFFFFFF {
			return statusBadArgument, nil
		}
		n := h.node
		// the card has room for the file's clusters, plus the free ones
		room := (fs.clusters(len(n.data))+fs.freeClusters())*ClusterSize - uint64(off)
		w := data
		if uint64(len(w)) > room {
			w = w[:room]
		}
		if end := int(off) + len(w); end > len(n.data) {
			n.data = append(n.data, make([]byte, end-len(n.data))...)
		}
		copy(n.data[off:], w)
		if len(w) > 0 {
			h.written = true
		}
		if len(w) < len(data) {
			return statusDiskFull, []byte{byte(len(w)), byte(len(w) >> 8)}
		}
		if flags&1 != 0 && h.written {
			fs.touch(n)
		}
		return ok()

	case opFSTrunc:
		h, st := fs.file(id, 2)
		if st != statusOK {
			return st, nil
		}
		if int64(size) > int64(len(h.node.data)) {
			return statusBadArgument, nil
		}
		h.node.data = h.node.data[:size:size]
		h.written = true
		return ok()

	case opFSCRC:
		h, st := fs.file(id, 1)
		if st != statusOK {
			return st, nil
		}
		if size > fs.limits.MaxCRC || int64(off)+int64(size) > int64(len(h.node.data)) {
			return statusBadArgument, nil
		}
		c := crc32.Update(crcIn, crc32.IEEETable, h.node.data[off:off+size])
		return ok(byte(c), byte(c>>8), byte(c>>16), byte(c>>24))

	case opFSOpenDir:
		if st := fs.newID(id, true); st != statusOK {
			return st, nil
		}
		comps, e := fs.checkPath(p, true)
		if e != nil {
			return fail(e)
		}
		n, e := fs.lookup(comps)
		if e != nil {
			if e.payload[0] == FRNoFile {
				e = ioErr(FRNoPath)
			}
			return fail(e)
		}
		if !n.dir {
			return fail(ioErr(FRNoPath))
		}
		n.readers++
		fs.handles[id] = &fsHandle{node: n, dir: true, mode: 1, list: append([]*fsNode(nil), n.children...)}
		return ok()

	case opFSReadDir:
		if id >= fs.limits.MaxHandles {
			return statusIDRange, nil
		}
		h := fs.handles[id]
		if h == nil {
			return statusIDNotFound, nil
		}
		if !h.dir || int(count) < 1+maxRecord {
			return statusBadArgument, nil
		}
		out := []byte{0}
		for len(h.list) > 0 && out[0] < 255 {
			rec := h.list[0].record()
			if len(out)+len(rec) > int(count) {
				break
			}
			out = append(out, rec...)
			out[0]++
			h.list = h.list[1:]
		}
		return ok(out...)
	}
	return statusBadOpcode, nil
}

// newID checks an ID for a new handle.
func (fs *filesystem) newID(id uint8, dir bool) status {
	switch {
	case id >= fs.limits.MaxHandles:
		return statusIDRange
	case fs.handles[id] != nil:
		return statusIDInUse
	case dir && fs.openCount(true) >= int(fs.limits.MaxDirs),
		!dir && fs.openCount(false) >= int(fs.limits.MaxFiles):
		return statusNoResources
	}
	return statusOK
}

// file finds an open file handle with access (1 read, 2 write).
func (fs *filesystem) file(id uint8, access uint8) (*fsHandle, status) {
	if id >= fs.limits.MaxHandles {
		return nil, statusIDRange
	}
	h := fs.handles[id]
	switch {
	case h == nil:
		return nil, statusIDNotFound
	case h.dir, h.mode&access == 0:
		return nil, statusBadArgument
	}
	return h, statusOK
}

func (fs *filesystem) open(comps []string, mode uint8) (*fsNode, *fsErr) {
	p, e := fs.parent(comps)
	if e != nil {
		return nil, e
	}
	name := comps[len(comps)-1]
	n := p.child(name)
	write := mode&2 != 0
	switch disp := mode >> 2 & 3; {
	case n == nil && disp == 0:
		return nil, ioErr(FRNoFile)
	case n != nil && disp == 1:
		return nil, ioErr(FRExist)
	case n == nil:
		n = &fsNode{name: name, parent: p, attr: attrArchive}
		fs.touch(n)
		p.children = append(p.children, n)
	case n.dir:
		return nil, ioErr(FRDenied)
	case n.writers > 0, write && n.readers > 0:
		return nil, ioErr(FRLocked)
	case write && n.attr&attrReadOnly != 0:
		return nil, ioErr(FRDenied)
	case disp == 2:
		n.data = nil
		fs.touch(n)
	}
	if write {
		n.writers++
	} else {
		n.readers++
	}
	return n, nil
}

func (fs *filesystem) mkdir(comps []string, existOK, parents bool) *fsErr {
	n := fs.root
	for i, c := range comps {
		last := i == len(comps)-1
		next := n.child(c)
		switch {
		case next != nil && next.dir && !last:
		case next != nil && last:
			if next.dir && existOK {
				return nil
			}
			return ioErr(FRExist)
		case next != nil:
			return ioErr(FRNoPath)
		case !last && !parents:
			return ioErr(FRNoPath)
		default:
			next = &fsNode{name: c, dir: true, parent: n, attr: attrDir}
			fs.touch(next)
			n.children = append(n.children, next)
		}
		n = next
	}
	return nil
}

func (fs *filesystem) rename(src, dst []string, replace bool) *fsErr {
	n, e := fs.lookup(src)
	if e != nil {
		return e
	}
	p, e := fs.parent(dst)
	if e != nil {
		return e
	}
	if n.readers > 0 || n.writers > 0 {
		return ioErr(FRLocked)
	}
	name := dst[len(dst)-1]
	if d := p.child(name); d != nil && d != n {
		switch {
		case !replace, d.dir:
			return ioErr(FRExist)
		case d.attr&attrReadOnly != 0:
			return ioErr(FRDenied)
		case d.readers > 0 || d.writers > 0:
			return ioErr(FRLocked)
		}
		d.unlink()
	}
	if n.parent != p {
		n.unlink()
		n.parent = p
		p.children = append(p.children, n)
	}
	n.name = name
	return nil
}

// --- test setup and inspection ---

// SetFilesystem turns the filesystem opcodes on or off (hello features bit 0).
// They are on when the device starts.
func (d *Device) SetFilesystem(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fs.enabled = on
}

// SetFSLimits sets the limits $60 reports. Call it while no session has open
// handles.
func (d *Device) SetFSLimits(l FSLimits) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fs.closeAll()
	d.fs.limits = l
	d.fs.handles = make([]*fsHandle, l.MaxHandles)
}

// SetCardMounted sets whether the card is present.
func (d *Device) SetCardMounted(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fs.mounted = on
}

// SetMSUActive sets whether MSU-1 streaming is active, which makes the
// filesystem opcodes answer BUSY.
func (d *Device) SetMSUActive(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fs.msu = on
}

// SetCardCapacity sets the card's size, in bytes.
func (d *Device) SetCardCapacity(n uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fs.capacity = n
}

func (d *Device) node(path string) (*fsNode, error) {
	comps, err := remexpath.Check(path, 1<<16)
	if err != nil {
		return nil, err
	}
	n, e := d.fs.lookup(comps)
	if e != nil {
		return nil, errors.New("not found")
	}
	return n, nil
}

// WriteFile stores a file on the card, creating its folders.
func (d *Device) WriteFile(path string, data []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	comps, err := remexpath.Check(path, 1<<16)
	if err != nil || comps == nil {
		return errors.New("bad path")
	}
	if len(comps) > 1 {
		if e := d.fs.mkdir(comps[:len(comps)-1], true, true); e != nil {
			return errFS
		}
	}
	n, e := d.fs.open(comps, 2|2<<2)
	if e != nil {
		return errFS
	}
	n.data = append([]byte(nil), data...)
	n.writers--
	return nil
}

// ReadFile returns a file's contents.
func (d *Device) ReadFile(path string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.node(path)
	if err != nil {
		return nil, err
	}
	if n.dir {
		return nil, errors.New("is a folder")
	}
	return append([]byte(nil), n.data...), nil
}

// MkdirAll creates a folder and its parents.
func (d *Device) MkdirAll(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	comps, err := remexpath.Check(path, 1<<16)
	if err != nil {
		return err
	}
	if comps == nil {
		return nil
	}
	if e := d.fs.mkdir(comps, true, true); e != nil {
		return errFS
	}
	return nil
}

// Exists reports whether a file or folder exists.
func (d *Device) Exists(path string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.node(path)
	return err == nil
}

// Names lists a folder's entries, in stored order.
func (d *Device) Names(path string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.node(path)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range n.children {
		names = append(names, c.name)
	}
	return names, nil
}

// SetAttr sets a file's or folder's attributes.
func (d *Device) SetAttr(path string, attr uint8) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.node(path)
	if err != nil {
		return err
	}
	n.attr = attr
	if n.dir {
		n.attr |= attrDir
	}
	return nil
}

// OpenHandles is how many file and folder handles are open.
func (d *Device) OpenHandles() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fs.openCount(false) + d.fs.openCount(true)
}
