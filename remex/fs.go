package remex

// The Remex filesystem opcodes $60-$6F (REMEX.md section 10): requests on the
// session, and devices.RemexFilesystem on top of them.
//
// File and folder handles are IDs the host chooses. The Device hands them out
// from a pool sized by $60, shared by every caller; when the pool (or the
// device's limit of open files or folders) is exhausted, callers wait for a
// handle rather than fail, since several gRPC clients may share one device.
//
// A transfer does not hold the device for its whole length. Each batch of
// pipelined requests is sent while holding d.lock (so that no legacy command
// can end the session between them), and the responses are awaited without
// it, so that memory requests from other clients still go out between the
// chunks of a large file. At most fsWindow reads or writes are in flight
// per transfer.
//
// A legacy command (such as BootFile) ends the session, and the device closes
// every handle with it. A transfer that finds the session gone fails with
// Aborted.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/remex/remexpath"
	"google.golang.org/grpc/codes"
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

	// $68 mode bits
	openRead  = 1 << 0
	openWrite = 1 << 1

	// the longest entry record (section 10.5)
	maxRecord = 12 + 3*remexpath.MaxComponent

	// reads or writes in flight per transfer
	fsWindow = 4
)

// FSInfo is the $60 response (section 10.6.1).
type FSInfo struct {
	MaxHandles uint8
	MaxFiles   uint8
	MaxDirs    uint8
	// State bit 0: card mounted; bit 1: MSU-1 streaming active.
	State   uint8
	MaxPath uint16
	MaxIO   uint16
	MaxCRC  uint32
}

func parseFSInfo(p []byte) (i FSInfo, err error) {
	if len(p) < 12 {
		return i, fmt.Errorf("remex: filesystem info is %d bytes; want at least 12", len(p))
	}
	i.MaxHandles, i.MaxFiles, i.MaxDirs, i.State = p[0], p[1], p[2], p[3]
	i.MaxPath = binary.LittleEndian.Uint16(p[4:])
	i.MaxIO = binary.LittleEndian.Uint16(p[6:])
	i.MaxCRC = binary.LittleEndian.Uint32(p[8:])
	if i.MaxIO == 0 || i.MaxCRC == 0 {
		return i, fmt.Errorf("remex: filesystem info has max_io %d, max_crc %d", i.MaxIO, i.MaxCRC)
	}
	return i, nil
}

// parseEntry decodes one entry record (section 10.5) and returns the rest.
func parseEntry(p []byte) (e devices.RemexDirEntry, rest []byte, err error) {
	if len(p) < 12 {
		return e, nil, fmt.Errorf("remex: entry record is %d bytes; want at least 12", len(p))
	}
	n := int(binary.LittleEndian.Uint16(p[10:]))
	if len(p) < 12+n {
		return e, nil, fmt.Errorf("remex: entry record name of %d bytes is cut short", n)
	}
	e = devices.RemexDirEntry{
		Size:      binary.LittleEndian.Uint32(p),
		FDate:     binary.LittleEndian.Uint16(p[4:]),
		FTime:     binary.LittleEndian.Uint16(p[6:]),
		Attr:      p[8],
		ShortName: p[9]&1 != 0,
		Name:      string(p[12 : 12+n]),
	}
	return e, p[12+n:], nil
}

func u32le(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// handlePool hands out handle IDs, within the device's limits of open
// files and folders. It has its own lock: callers wait on it without holding
// the device.
type handlePool struct {
	mu       sync.Mutex
	used     []bool // by ID
	files    int
	dirs     int
	maxFiles int
	maxDirs  int
	changed  chan struct{} // closed, and replaced, whenever a handle is freed
}

// setLimits sizes the pool from $60.
func (p *handlePool) setLimits(i FSInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.used) != int(i.MaxHandles) && p.files+p.dirs == 0 {
		p.used = make([]bool, i.MaxHandles)
	}
	p.maxFiles, p.maxDirs = int(i.MaxFiles), int(i.MaxDirs)
}

// acquire waits for a free handle ID for a file, or with dir a folder.
func (p *handlePool) acquire(ctx context.Context, dir bool) (uint8, error) {
	for {
		p.mu.Lock()
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		count, limit := &p.files, p.maxFiles
		if dir {
			count, limit = &p.dirs, p.maxDirs
		}
		if limit == 0 || len(p.used) == 0 {
			p.mu.Unlock()
			return 0, devices.WithCode(codes.ResourceExhausted, errors.New("the device allows no open files or folders"))
		}
		if *count < limit {
			for id, used := range p.used {
				if !used {
					p.used[id] = true
					*count++
					p.mu.Unlock()
					return uint8(id), nil
				}
			}
		}
		ch := p.changed
		p.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (p *handlePool) release(id uint8, dir bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if int(id) >= len(p.used) || !p.used[id] {
		return
	}
	p.used[id] = false
	if dir {
		p.dirs--
	} else {
		p.files--
	}
	if p.changed != nil {
		close(p.changed)
	}
	p.changed = make(chan struct{})
}

// errFSSession means the session a transfer's handle was opened in has
// ended, and the device has closed the handle.
var errFSSession = errors.New("remex: the session ended during the file operation (a legacy command such as BootFile ran, or the device was reset)")

func (d *Device) fsUnsupported() error {
	return d.NonFatalError(devices.WithCode(codes.Unimplemented, errors.New("the device does not offer the Remex filesystem")))
}

func (d *Device) fsPath(path string) ([]byte, error) {
	if len(path) > 0xFFFF {
		return nil, d.NonFatalError(devices.WithCode(codes.InvalidArgument, fmt.Errorf("path of %d bytes is too long", len(path))))
	}
	b := binary.LittleEndian.AppendUint16(make([]byte, 0, 2+len(path)), uint16(len(path)))
	return append(b, path...), nil
}

// fsLocked returns the session to send filesystem requests on, entering
// Remex if needed, and the device's filesystem limits. ok is false when the
// device has no Remex filesystem. The caller holds d.lock.
func (d *Device) fsLocked(ctx context.Context) (s *Session, info FSInfo, ok bool, err error) {
	s, err = d.EnsureSession(ctx)
	if err != nil || s == nil || !s.Hello().HasFilesystem() {
		return nil, info, false, err
	}
	if d.st.fsInfoSession != s {
		p, err := s.call(ctx, opFSInfo)
		if err != nil {
			return nil, info, false, d.requestError("filesystem info", err)
		}
		if info, err = parseFSInfo(p); err != nil {
			return nil, info, false, d.FatalError(err)
		}
		d.st.fsInfo, d.st.fsInfoSession = info, s
		d.fsHandles.setLimits(info)
	}
	return s, d.st.fsInfo, true, nil
}

// FSAvailable reports whether filesystem requests go through Remex, which
// they do whenever the device offers the filesystem opcodes.
func (d *Device) FSAvailable(ctx context.Context) (bool, error) {
	ctx, unlock, err := d.LockOp(ctx, "remex filesystem")
	if err != nil {
		return false, err
	}
	defer unlock()
	_, _, ok, err := d.fsLocked(ctx)
	return ok, err
}

// fsBegin runs start, which sends requests, with the device's session. ok is
// false (and start is not run) when the device has no Remex filesystem.
func (d *Device) fsBegin(ctx context.Context, start func(s *Session, info FSInfo) error) (s *Session, info FSInfo, ok bool, err error) {
	ctx, unlock, err := d.LockOp(ctx, "remex filesystem")
	if err != nil {
		return
	}
	defer unlock()
	s, info, ok, err = d.fsLocked(ctx)
	if err != nil || !ok {
		return
	}
	if err = start(s, info); err != nil {
		err = d.requestError("filesystem request", err)
	}
	return
}

// fsSend runs start, which sends requests on s, while holding the device. It
// fails with Aborted if s is no longer the device's session.
func (d *Device) fsSend(ctx context.Context, s *Session, start func() error) error {
	ctx, unlock, err := d.LockOp(ctx, "remex filesystem")
	if err != nil {
		return err
	}
	defer unlock()
	if d.st.session != s || s.Err() != nil {
		return d.NonFatalError(devices.WithCode(codes.Aborted, errFSSession))
	}
	if err = start(); err != nil {
		return d.requestError("filesystem request", err)
	}
	return nil
}

// fsOpen takes a handle and sends its open request, and any that follow it,
// through start. It retries when the session changed while it waited for the
// handle. On success the caller must close the handle with fsClose.
func (d *Device) fsOpen(ctx context.Context, dir bool, start func(s *Session, info FSInfo, id uint8) error) (s *Session, info FSInfo, id uint8, ok bool, err error) {
	for attempt := 0; ; attempt++ {
		ctx2, unlock, lerr := d.LockOp(ctx, "remex filesystem")
		if lerr != nil {
			return s, info, 0, false, lerr
		}
		s, info, ok, err = d.fsLocked(ctx2)
		unlock()
		if err != nil || !ok {
			return
		}
		if id, err = d.fsHandles.acquire(ctx, dir); err != nil {
			if ctx.Err() != nil {
				err = d.callerGaveUp("remex filesystem", "waiting for a free file handle", err)
			} else {
				err = d.NonFatalError(err)
			}
			return
		}
		err = d.fsSend(ctx, s, func() error { return start(s, info, id) })
		if err == nil {
			return
		}
		d.fsHandles.release(id, dir)
		if !errors.Is(err, errFSSession) || attempt >= 2 {
			return
		}
	}
}

// fsClose closes handle id, and frees it once the device has answered. It does
// not give up when the caller's context ends. The error is the device's.
func (d *Device) fsClose(s *Session, id uint8, dir bool) error {
	defer d.fsHandles.release(id, dir)
	ctx, cancel := context.WithTimeout(context.Background(), d.opts.timeouts().NoData)
	defer cancel()
	var c *pendingCall
	err := d.fsSend(ctx, s, func() (err error) {
		c, err = s.start(opFSClose, []byte{id})
		return
	})
	if err != nil {
		// the session is gone, and the handle with it
		return err
	}
	_, err = c.wait(ctx)
	return err
}

// fsCall sends one request and waits for its response.
func (d *Device) fsCall(ctx context.Context, what string, op uint8, payload ...[]byte) ([]byte, error) {
	var c *pendingCall
	_, _, ok, err := d.fsBegin(ctx, func(s *Session, _ FSInfo) (err error) {
		c, err = s.start(op, payload...)
		return
	})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, d.fsUnsupported()
	}
	p, err := c.wait(ctx)
	return p, d.requestError(what, err)
}

// --- devices.RemexFilesystem ---

func (d *Device) RemexFilesystemInfo(ctx context.Context, freeSpace bool) (out devices.RemexFilesystemInfo, err error) {
	var ci, cf *pendingCall
	_, _, ok, err := d.fsBegin(ctx, func(s *Session, _ FSInfo) (err error) {
		if ci, err = s.start(opFSInfo); err != nil || !freeSpace {
			return
		}
		cf, err = s.start(opFSFree)
		return
	})
	if err != nil {
		return out, err
	}
	if !ok {
		return out, d.fsUnsupported()
	}
	p, err := ci.wait(ctx)
	if err != nil {
		return out, d.requestError("filesystem info", err)
	}
	i, err := parseFSInfo(p)
	if err != nil {
		return out, d.FatalError(err)
	}
	out = devices.RemexFilesystemInfo{
		MaxHandles:  int(i.MaxHandles),
		MaxFiles:    int(i.MaxFiles),
		MaxDirs:     int(i.MaxDirs),
		MaxPath:     int(i.MaxPath),
		MaxIO:       int(i.MaxIO),
		MaxCRC:      i.MaxCRC,
		CardMounted: i.State&1 != 0,
		MSU1Active:  i.State&2 != 0,
	}
	if cf != nil {
		p, err = cf.wait(ctx)
		if err != nil {
			return out, d.requestError("free space", err)
		}
		if len(p) < 12 {
			return out, d.FatalError(fmt.Errorf("remex: free space is %d bytes; want 12", len(p)))
		}
		out.ClusterBytes = binary.LittleEndian.Uint32(p)
		out.TotalClusters = binary.LittleEndian.Uint32(p[4:])
		out.FreeClusters = binary.LittleEndian.Uint32(p[8:])
	}
	return out, nil
}

func (d *Device) RemexStat(ctx context.Context, path string) (e devices.RemexDirEntry, err error) {
	pf, err := d.fsPath(path)
	if err != nil {
		return
	}
	p, err := d.fsCall(ctx, "stat", opFSStat, pf)
	if err != nil {
		return
	}
	if e, _, err = parseEntry(p); err != nil {
		err = d.FatalError(err)
	}
	return
}

func (d *Device) RemexMakeDirectory(ctx context.Context, path string, existOK, parents bool) error {
	pf, err := d.fsPath(path)
	if err != nil {
		return err
	}
	var flags uint8
	if existOK {
		flags |= 1
	}
	if parents {
		flags |= 2
	}
	_, err = d.fsCall(ctx, "make folder", opFSMkdir, []byte{flags}, pf)
	return err
}

func (d *Device) RemexRemove(ctx context.Context, path string) error {
	pf, err := d.fsPath(path)
	if err != nil {
		return err
	}
	_, err = d.fsCall(ctx, "remove", opFSRemove, pf)
	return err
}

func (d *Device) RemexRename(ctx context.Context, from, to string, replace bool) error {
	pf, err := d.fsPath(from)
	if err != nil {
		return err
	}
	pt, err := d.fsPath(to)
	if err != nil {
		return err
	}
	var flags uint8
	if replace {
		flags = 1
	}
	_, err = d.fsCall(ctx, "rename", opFSRename, []byte{flags}, pf, pt)
	return err
}

func (d *Device) RemexSetFileInfo(ctx context.Context, path string, info devices.RemexSetFileInfo) error {
	pf, err := d.fsPath(path)
	if err != nil {
		return err
	}
	b := make([]byte, 7)
	if info.SetTime {
		b[0] |= 1
	}
	if info.SetAttr {
		b[0] |= 2
	}
	binary.LittleEndian.PutUint16(b[1:], info.FDate)
	binary.LittleEndian.PutUint16(b[3:], info.FTime)
	b[5], b[6] = info.Attr, info.AttrMask
	_, err = d.fsCall(ctx, "set file info", opFSSetInfo, b, pf)
	return err
}

func (d *Device) RemexListDirectory(ctx context.Context, path string, deliver func([]devices.RemexDirEntry) error) error {
	pf, err := d.fsPath(path)
	if err != nil {
		return err
	}
	var open, read *pendingCall
	var maxBytes []byte
	s, _, id, ok, err := d.fsOpen(ctx, true, func(s *Session, info FSInfo, id uint8) (err error) {
		maxBytes = binary.LittleEndian.AppendUint16(nil, uint16(max(1+maxRecord, int(info.MaxIO))))
		if open, err = s.start(opFSOpenDir, []byte{id}, pf); err != nil {
			return
		}
		read, err = s.start(opFSReadDir, []byte{id}, maxBytes)
		return
	})
	if err != nil {
		return err
	}
	if !ok {
		return d.fsUnsupported()
	}
	defer func() { _ = d.fsClose(s, id, true) }()

	if _, err = open.wait(ctx); err != nil {
		return d.requestError("open folder", err)
	}
	for {
		p, err := read.wait(ctx)
		if err != nil {
			return d.requestError("read folder", err)
		}
		if len(p) < 1 {
			return d.FatalError(errors.New("remex: empty read folder response"))
		}
		count := int(p[0])
		if count == 0 {
			return nil
		}
		// ask for the next batch while this one is delivered
		if err = d.fsSend(ctx, s, func() (err error) {
			read, err = s.start(opFSReadDir, []byte{id}, maxBytes)
			return
		}); err != nil {
			return err
		}
		entries := make([]devices.RemexDirEntry, count)
		p = p[1:]
		for i := range entries {
			if entries[i], p, err = parseEntry(p); err != nil {
				return d.FatalError(err)
			}
		}
		if err = deliver(entries); err != nil {
			return err
		}
	}
}

func (d *Device) RemexReadFile(ctx context.Context, path string, offset, length uint32, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (n uint32, err error) {
	pf, err := d.fsPath(path)
	if err != nil {
		return 0, err
	}

	type read struct {
		c   *pendingCall
		off uint64
		k   uint64 // bytes asked for
	}
	var pend []read
	next := uint64(offset)
	// Until the size is known, read ahead as if the file were long enough.
	end := uint64(offset) + uint64(length)
	if length == 0 {
		end = 1 << 32
	}
	sendReads := func(s *Session, info FSInfo, id uint8) error {
		for len(pend) < fsWindow && next < end {
			k := min(uint64(info.MaxIO), end-next)
			c, err := s.start(opFSRead, []byte{id}, u32le(uint32(next)), []byte{byte(k), byte(k >> 8)})
			if err != nil {
				return err
			}
			pend = append(pend, read{c, next, k})
			next += k
		}
		return nil
	}

	var open *pendingCall
	s, info, id, ok, err := d.fsOpen(ctx, false, func(s *Session, info FSInfo, id uint8) (err error) {
		if open, err = s.start(opFSOpen, []byte{id, openRead}, pf); err != nil {
			return
		}
		return sendReads(s, info, id)
	})
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, d.fsUnsupported()
	}
	defer func() { _ = d.fsClose(s, id, false) }()

	p, err := open.wait(ctx)
	if err != nil {
		return 0, d.requestError("open file", err)
	}
	if len(p) < 4 {
		return 0, d.FatalError(fmt.Errorf("remex: open file response is %d bytes; want 4", len(p)))
	}
	size := binary.LittleEndian.Uint32(p)
	if sizeReceived != nil {
		sizeReceived(size)
	}
	end = min(end, uint64(size))
	if end < uint64(offset) {
		end = uint64(offset)
	}
	total := uint32(end - uint64(offset))
	if progress != nil {
		progress(0, total)
	}

	for pos := uint64(offset); pos < end; {
		if len(pend) == 0 {
			if err = d.fsSend(ctx, s, func() error { return sendReads(s, info, id) }); err != nil {
				return n, err
			}
		}
		r := pend[0]
		pend = pend[1:]
		data, err := r.c.wait(ctx)
		if err != nil {
			return n, d.requestError("read file", err)
		}
		if r.off != pos {
			return n, d.FatalError(fmt.Errorf("remex: read file: response for offset %d at offset %d", r.off, pos))
		}
		short := uint64(len(data)) < r.k
		data = data[:min(uint64(len(data)), end-pos)]
		if len(data) == 0 {
			return n, d.NonFatalError(devices.WithCode(codes.DataLoss, fmt.Errorf("remex: read file: %q ended at %d bytes, before %d", path, pos, end)))
		}
		if _, err = w.Write(data); err != nil {
			return n, d.NonFatalError(err)
		}
		pos += uint64(len(data))
		n += uint32(len(data))
		if progress != nil {
			progress(n, total)
		}
		if short && pos < end {
			// a short read before the end: the next read would leave a gap
			return n, d.NonFatalError(devices.WithCode(codes.DataLoss, fmt.Errorf("remex: read file: short read at offset %d", r.off)))
		}
		if len(pend) < fsWindow && next < end {
			if err = d.fsSend(ctx, s, func() error { return sendReads(s, info, id) }); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

func tempName() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "~remex" + hex.EncodeToString(b[:]) + ".tmp"
}

func (d *Device) RemexWriteFile(ctx context.Context, req devices.RemexWriteFileRequest, r io.Reader, progress devices.ProgressReportFunc) (res devices.RemexWriteFileResult, err error) {
	invalid := func(format string, a ...any) error {
		return d.NonFatalError(devices.WithCode(codes.InvalidArgument, fmt.Errorf(format, a...)))
	}
	if req.Mode > devices.RemexWriteOpenOrCreate {
		return res, invalid("unknown write mode %d", req.Mode)
	}
	if uint64(req.Offset)+uint64(req.Size) > 0xFFFFFFFF {
		return res, invalid("offset %d + size %d is past 4 GiB - 1", req.Offset, req.Size)
	}
	disp := uint8(req.Mode)
	path := req.Path
	if req.Atomic {
		if req.Offset != 0 || (req.Mode != devices.RemexWriteCreateNew && req.Mode != devices.RemexWriteTruncate) {
			return res, invalid("an atomic write needs offset 0 and mode create-new or truncate")
		}
		if _, err = remexpath.Check(req.Path, 1<<16); err != nil || req.Path == "/" {
			return res, d.NonFatalError(devices.WithCode(codes.InvalidArgument, fmt.Errorf("%q: %w", req.Path, remexpath.ErrBadPath)))
		}
		dir, _ := remexpath.Split(req.Path)
		path = remexpath.Join(dir, tempName())
		disp = uint8(devices.RemexWriteCreateNew)
	}
	pf, err := d.fsPath(path)
	if err != nil {
		return res, err
	}
	mode := openWrite | disp<<2
	if req.Verify {
		mode |= openRead
	}

	var open *pendingCall
	s, info, id, ok, err := d.fsOpen(ctx, false, func(s *Session, info FSInfo, id uint8) (err error) {
		open, err = s.start(opFSOpen, []byte{id, mode}, pf)
		return
	})
	if err != nil {
		return res, err
	}
	if !ok {
		return res, d.fsUnsupported()
	}
	isOpen, tmpCreated := true, false
	defer func() {
		if isOpen {
			_ = d.fsClose(s, id, false)
		}
		if tmpCreated && err != nil {
			// whatever session is current: the temporary file outlives it
			cctx, cancel := context.WithTimeout(context.Background(), d.opts.timeouts().NoData)
			_ = d.RemexRemove(cctx, path)
			cancel()
		}
	}()

	p, err := open.wait(ctx)
	if err != nil {
		return res, d.requestError("open file", err)
	}
	if len(p) < 4 {
		return res, d.FatalError(fmt.Errorf("remex: open file response is %d bytes; want 4", len(p)))
	}
	tmpCreated = req.Atomic
	openSize := binary.LittleEndian.Uint32(p)

	type write struct {
		c *pendingCall
		n uint32
	}
	var pend []write
	var committed uint32
	waitOne := func() error {
		wr := pend[0]
		pend = pend[1:]
		if _, err := wr.c.wait(ctx); err != nil {
			var se *StatusError
			if errors.As(err, &se) && se.Status == StatusDiskFull && len(se.Payload) >= 2 {
				committed += uint32(binary.LittleEndian.Uint16(se.Payload))
			}
			return d.requestError("write file", err)
		}
		committed += wr.n
		if progress != nil {
			progress(committed, req.Size)
		}
		return nil
	}

	buf := make([]byte, info.MaxIO)
	var crc uint32
	for sent := uint32(0); sent < req.Size; {
		k := min(uint32(info.MaxIO), req.Size-sent)
		if _, err = io.ReadFull(r, buf[:k]); err != nil {
			return res, d.NonFatalError(fmt.Errorf("remex: write file: reading the data at %d of %d bytes: %w", sent, req.Size, err))
		}
		crc = crc32.Update(crc, crc32.IEEETable, buf[:k])
		var c *pendingCall
		err = d.fsSend(ctx, s, func() (err error) {
			c, err = s.start(opFSWrite, []byte{id, 0}, u32le(req.Offset+sent), buf[:k])
			return
		})
		if err != nil {
			return res, err
		}
		pend = append(pend, write{c, k})
		sent += k
		for len(pend) >= fsWindow {
			if err = waitOne(); err != nil {
				return res, err
			}
		}
	}
	for len(pend) > 0 {
		if err = waitOne(); err != nil {
			return res, err
		}
	}
	res.CRC32 = crc
	res.Size = max(openSize, req.Offset+req.Size)

	if req.Verify {
		var dcrc uint32
		if dcrc, err = d.fsCRC(ctx, s, id, info, req.Offset, req.Size); err != nil {
			return res, err
		}
		if dcrc != crc {
			err = d.NonFatalError(devices.WithCode(codes.DataLoss,
				fmt.Errorf("remex: write file: the device's CRC-32 of %q is %08X; the data's is %08X", path, dcrc, crc)))
			return res, err
		}
		res.Verified = true
	}

	// close, which flushes the file to the card
	isOpen = false
	if err = d.fsClose(s, id, false); err != nil {
		return res, d.requestError("close file", err)
	}

	if req.Atomic {
		var flags uint8
		if req.Mode == devices.RemexWriteTruncate {
			flags = 1
		}
		pt, _ := d.fsPath(req.Path)
		if _, err = d.fsCall(ctx, "rename", opFSRename, []byte{flags}, pf, pt); err != nil {
			return res, err
		}
	}
	return res, nil
}

// fsCRC computes the device's CRC-32 of length bytes from offset of open file
// id, in pieces of max_crc bytes.
func (d *Device) fsCRC(ctx context.Context, s *Session, id uint8, info FSInfo, offset, length uint32) (crc uint32, err error) {
	for done := uint32(0); done < length; {
		k := min(info.MaxCRC, length-done)
		var c *pendingCall
		err = d.fsSend(ctx, s, func() (err error) {
			c, err = s.start(opFSCRC, []byte{id}, u32le(offset+done), u32le(k), u32le(crc))
			return
		})
		if err != nil {
			return
		}
		p, err := c.wait(ctx)
		if err != nil {
			return 0, d.requestError("file CRC-32", err)
		}
		if len(p) < 4 {
			return 0, d.FatalError(fmt.Errorf("remex: CRC-32 response is %d bytes; want 4", len(p)))
		}
		crc = binary.LittleEndian.Uint32(p)
		done += k
	}
	return crc, nil
}

func (d *Device) RemexTruncateFile(ctx context.Context, path string, size uint32) error {
	pf, err := d.fsPath(path)
	if err != nil {
		return err
	}
	var open, trunc *pendingCall
	s, _, id, ok, err := d.fsOpen(ctx, false, func(s *Session, _ FSInfo, id uint8) (err error) {
		if open, err = s.start(opFSOpen, []byte{id, openWrite}, pf); err != nil {
			return
		}
		trunc, err = s.start(opFSTrunc, []byte{id}, u32le(size))
		return
	})
	if err != nil {
		return err
	}
	if !ok {
		return d.fsUnsupported()
	}
	isOpen := true
	defer func() {
		if isOpen {
			_ = d.fsClose(s, id, false)
		}
	}()
	if _, err = open.wait(ctx); err != nil {
		return d.requestError("open file", err)
	}
	if _, err = trunc.wait(ctx); err != nil {
		return d.requestError("truncate file", err)
	}
	isOpen = false
	return d.requestError("close file", d.fsClose(s, id, false))
}

func (d *Device) RemexFileCRC32(ctx context.Context, path string, offset, length uint32) (crc uint32, n uint32, err error) {
	pf, err := d.fsPath(path)
	if err != nil {
		return
	}
	var open *pendingCall
	s, info, id, ok, err := d.fsOpen(ctx, false, func(s *Session, _ FSInfo, id uint8) (err error) {
		open, err = s.start(opFSOpen, []byte{id, openRead}, pf)
		return
	})
	if err != nil {
		return
	}
	if !ok {
		return 0, 0, d.fsUnsupported()
	}
	defer func() { _ = d.fsClose(s, id, false) }()
	p, err := open.wait(ctx)
	if err != nil {
		return 0, 0, d.requestError("open file", err)
	}
	if len(p) < 4 {
		return 0, 0, d.FatalError(fmt.Errorf("remex: open file response is %d bytes; want 4", len(p)))
	}
	size := binary.LittleEndian.Uint32(p)
	if offset > size || (length != 0 && uint64(offset)+uint64(length) > uint64(size)) {
		return 0, 0, d.NonFatalError(devices.WithCode(codes.OutOfRange,
			fmt.Errorf("remex: file CRC-32: range %d+%d is past the end of %q (%d bytes)", offset, length, path, size)))
	}
	if length == 0 {
		length = size - offset
	}
	if length == 0 {
		return 0, 0, nil
	}
	crc, err = d.fsCRC(ctx, s, id, info, offset, length)
	return crc, length, err
}
