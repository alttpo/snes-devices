package fxpakpro

// devices.DeviceFilesystemExt: the filesystem opcodes $10-$13 and the EXT
// flag on GET, PUT and MV (README.USB-Extensions.md sections 4-5). Like every
// file command, these end a watch session, which comes back when the
// operation is done.

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"path"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

func (d *Device) StatFile(ctx context.Context, p string, freeSpace bool) (st devices.FileStat, err error) {
	if !d.ext.has(extCapStat) || (freeSpace && !d.ext.has(extCapStatVolume)) {
		return st, d.unsupported("stat")
	}
	ctx, unlock, err := d.lockOp(ctx, "stat")
	if err != nil {
		return
	}
	defer unlock()
	return d.stat(ctx, p, freeSpace)
}

// stat is StatFile with the operation lock held.
func (d *Device) stat(ctx context.Context, p string, freeSpace bool) (st devices.FileStat, err error) {
	flags := FlagNONE
	if freeSpace {
		flags = FlagEXT
	}
	sb := newCommand(OpSTAT, SpaceFILE, flags)
	if err = putPath(sb, p); err != nil {
		return st, d.NonFatalError(err)
	}
	rsp, err := d.simpleCommand(ctx, "stat", sb)
	if err != nil {
		return
	}
	st = devices.FileStat{
		Size:          binary.BigEndian.Uint32(rsp[6:10]),
		FatDate:       binary.BigEndian.Uint16(rsp[10:12]),
		FatTime:       binary.BigEndian.Uint16(rsp[12:14]),
		FatAttributes: rsp[14],
		ClusterBytes:  binary.BigEndian.Uint32(rsp[16:20]),
		TotalClusters: binary.BigEndian.Uint32(rsp[20:24]),
		FreeClusters:  binary.BigEndian.Uint32(rsp[24:28]),
	}
	return
}

func (d *Device) MoveFile(ctx context.Context, p, newPath string, replace bool) error {
	if !d.ext.has(extCapMove) {
		return d.unsupported("move")
	}
	ctx, unlock, err := d.lockOp(ctx, "move")
	if err != nil {
		return err
	}
	defer unlock()
	return d.move(ctx, p, newPath, replace)
}

// move is MoveFile with the operation lock held.
func (d *Device) move(ctx context.Context, p, newPath string, replace bool) error {
	sb := newCommand(OpMV, SpaceFILE, FlagEXT)
	if replace {
		sb[7] = 1
	}
	if err := putPath(sb, p); err != nil {
		return d.NonFatalError(err)
	}
	if len(newPath) > 243 {
		return d.NonFatalError(invalidArgument("the new path is longer than 243 bytes"))
	}
	for i := 0; i < len(newPath); i++ {
		if newPath[i] == 0 {
			return d.NonFatalError(invalidArgument("the new path contains a NUL byte"))
		}
	}
	copy(sb[8:], newPath)
	_, err := d.simpleCommand(ctx, "move", sb)
	return err
}

func (d *Device) SetFileInfo(ctx context.Context, p string, info devices.SetFileInfo) error {
	if !d.ext.has(extCapSetInfo) {
		return d.unsupported("set file info")
	}
	if info.FatAttributesMask&^0x27 != 0 {
		return d.NonFatalError(invalidArgument("attribute mask $%02X: only $01, $02, $04 and $20 can be set", info.FatAttributesMask))
	}
	sb := newCommand(OpSETINFO, SpaceFILE, FlagNONE)
	if err := putPath(sb, p); err != nil {
		return d.NonFatalError(err)
	}
	if info.SetTime {
		sb[8] |= 1
		binary.BigEndian.PutUint16(sb[9:], info.FatDate)
		binary.BigEndian.PutUint16(sb[11:], info.FatTime)
	}
	if info.SetAttr {
		sb[8] |= 2
		sb[13] = info.FatAttributes & info.FatAttributesMask
		sb[14] = info.FatAttributesMask
	}
	ctx, unlock, err := d.lockOp(ctx, "set file info")
	if err != nil {
		return err
	}
	defer unlock()
	_, err = d.simpleCommand(ctx, "set file info", sb)
	return err
}

func (d *Device) TruncateFile(ctx context.Context, p string, size uint32) error {
	if !d.ext.has(extCapTruncate) {
		return d.unsupported("truncate")
	}
	ctx, unlock, err := d.lockOp(ctx, "truncate")
	if err != nil {
		return err
	}
	defer unlock()
	return d.truncate(ctx, p, size)
}

// truncate is TruncateFile with the operation lock held.
func (d *Device) truncate(ctx context.Context, p string, size uint32) error {
	sb := newCommand(OpTRUNCATE, SpaceFILE, FlagNONE)
	if err := putPath(sb, p); err != nil {
		return d.NonFatalError(err)
	}
	binary.BigEndian.PutUint32(sb[252:], size)
	_, err := d.simpleCommand(ctx, "truncate", sb)
	return err
}

// crcMaxPaths is how many paths one $10 CRC command takes.
const crcMaxPaths = 16

// statusCRCBusy is sd2snes+'s answer to $10 CRC outside its menu.
const statusCRCBusy = 2

func (d *Device) FileCRC32(ctx context.Context, mode sni.FileCRC32Mode, files []devices.FileCRC32File) ([]devices.FileCRC32Result, error) {
	switch mode {
	case sni.FileCRC32Mode_FileCRC32ModeFile:
		if !d.ext.has(extCapCRC) {
			return nil, d.unsupported("crc32")
		}
	case sni.FileCRC32Mode_FileCRC32ModeKey:
		if !d.ext.has(extCapCRC | extCapCRCKey) {
			return nil, d.unsupported("crc32 quick keys")
		}
	default:
		return nil, d.NonFatalError(invalidArgument("crc32: unknown mode %v", mode))
	}
	for _, f := range files {
		if err := checkCRCFile(mode, f); err != nil {
			return nil, d.NonFatalError(err)
		}
		if f.Length != 0 && !d.ext.has(extCapCRCLength) {
			return nil, d.unsupported("crc32 with a length")
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	ctx, unlock, err := d.lockOp(ctx, "crc32")
	if err != nil {
		return nil, err
	}
	defer unlock()
	return d.crc32(ctx, mode, files)
}

// checkCRCFile checks one file of a FileCRC32 request.
func checkCRCFile(mode sni.FileCRC32Mode, f devices.FileCRC32File) error {
	if f.Path == "" {
		return invalidArgument("crc32: empty path")
	}
	if len(f.Path) > 255 {
		return invalidArgument("crc32: path is longer than 255 bytes")
	}
	for i := 0; i < len(f.Path); i++ {
		if f.Path[i] == 0 {
			return invalidArgument("crc32: path contains a NUL byte")
		}
	}
	if mode == sni.FileCRC32Mode_FileCRC32ModeKey && (f.Offset != 0 || f.Length != 0) {
		return invalidArgument("crc32: quick keys take no offset or length")
	}
	return nil
}

// crc32 is FileCRC32 with the operation lock held and the files checked.
//
// $10 CRC (sd2snes+'s layout, README.USB-Extensions.md section 6.1) takes up
// to 16 paths; the offset (as a resume point) and the length apply to the
// first only. So a command starts with any file and goes on with as many
// whole files as fit. The device reads for about 100 ms per command, then
// says how many paths it finished and where the next one stopped; the next
// command starts there.
func (d *Device) crc32(ctx context.Context, mode sni.FileCRC32Mode, files []devices.FileCRC32File) ([]devices.FileCRC32Result, error) {
	key := mode == sni.FileCRC32Mode_FileCRC32ModeKey
	res := make([]devices.FileCRC32Result, len(files))

	// resume point of files[i]: where the next command starts it, and the
	// CRC register there; $FFFFFFFF is zlib's initial register
	i := 0
	off, reg := files[0].Offset, uint32(0xFFFFFFFF)
	for i < len(files) {
		sb := newCommand(OpCRC, SpaceFILE, FlagNONE)
		first := files[i]
		binary.BigEndian.PutUint32(sb[8:], off)
		binary.BigEndian.PutUint32(sb[12:], reg)
		if first.Length != 0 {
			// what is left of the range; never 0, which would mean to the end
			hashed := off - first.Offset
			binary.BigEndian.PutUint32(sb[252:], first.Length-hashed)
		}
		if key {
			sb[16] = 1
		}
		// the paths: the first, then whole files while they fit
		p, n := 256, 0
		for j := i; j < len(files) && n < crcMaxPaths; j++ {
			f := files[j]
			if j > i && (f.Offset != 0 || f.Length != 0) {
				break
			}
			if p+len(f.Path)+1 > 512 {
				break
			}
			copy(sb[p:], f.Path)
			p += len(f.Path) + 1
			n++
		}

		rsp, err := d.crcCommand(ctx, sb)
		if err != nil {
			return nil, err
		}
		done, partial := int(rsp[6]), rsp[7] == 1
		if done > n || (done == n && partial) {
			return nil, d.FatalError(fmt.Errorf("crc32: the device finished %d of %d paths (partial %v)", done, n, partial))
		}
		for k := 0; k < done; k++ {
			e := rsp[16+12*k : 28+12*k]
			f := files[i+k]
			r := devices.FileCRC32Result{Status: sni.FileCRC32Status(e[0])}
			if r.Status == sni.FileCRC32Status_FileCRC32StatusOK {
				if key && e[1] != 1 {
					// firmware that ignores key mode hashes whole files
					return nil, d.NonFatalError(devices.WithCode(codes.Unimplemented,
						fmt.Errorf("crc32: the device hashed %s whole instead of its quick key", f.Path)))
				}
				r.Size = binary.BigEndian.Uint32(e[4:8])
				r.CRC32 = binary.BigEndian.Uint32(e[8:12])
				if key {
					r.Header = sni.FileCRC32Header(e[2])
				} else {
					if f.Offset > r.Size {
						return nil, d.FatalError(fmt.Errorf("crc32: the device hashed %s from %d, past its end (%d bytes)", f.Path, f.Offset, r.Size))
					}
					r.Offset = f.Offset
					r.Length = r.Size - f.Offset
					if f.Length != 0 {
						r.Length = min(r.Length, f.Length)
					}
				}
			}
			res[i+k] = r
		}
		if done > 0 {
			i += done
			if i < len(files) {
				off, reg = files[i].Offset, 0xFFFFFFFF
			}
		}
		if !partial {
			if done == 0 {
				return nil, d.FatalError(fmt.Errorf("crc32: the device finished no path and none in part"))
			}
			continue
		}
		// files[i] was started and not finished
		if key {
			return nil, d.FatalError(fmt.Errorf("crc32: the device split the quick key of %s", files[i].Path))
		}
		f := files[i]
		next := binary.BigEndian.Uint32(rsp[8:12])
		if next <= off || (f.Length != 0 && next-f.Offset >= f.Length) {
			return nil, d.FatalError(fmt.Errorf("crc32: the device resumes %s at %d after %d", f.Path, next, off))
		}
		off, reg = next, binary.BigEndian.Uint32(rsp[12:16])
	}
	return res, nil
}

// crcCommand sends one $10 CRC command and returns its response block.
func (d *Device) crcCommand(ctx context.Context, sb []byte) (rsp []byte, err error) {
	rsp, err = d.simpleCommand(ctx, "crc32", sb)
	if err != nil && rsp != nil && rsp[5] == statusCRCBusy {
		// sd2snes+ serves CRC only in its menu
		return nil, d.NonFatalError(devices.WithCode(codes.Unavailable, fmt.Errorf("crc32: the device cannot compute CRCs now (sd2snes+ does only in its menu)")))
	}
	return
}

func (d *Device) ReadFile(ctx context.Context, p string, offset, length uint32, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (n uint32, err error) {
	if !d.ext.has(extCapFileOff) || (length != 0 && !d.ext.has(extCapFileLen)) {
		return 0, d.unsupported("read file")
	}
	sb := newCommand(OpGET, SpaceFILE, FlagEXT)
	if err = putPath(sb, p); err != nil {
		return 0, d.NonFatalError(err)
	}
	binary.BigEndian.PutUint32(sb[fileOffAt:], offset)
	binary.BigEndian.PutUint32(sb[252:], length)

	ctx, unlock, err := d.lockOp(ctx, "read file")
	if err != nil {
		return
	}
	defer unlock()

	return transact(d, ctx, "read file", func(ctx context.Context, t *txn) (n uint32, err error) {
		// once the caller gives up, the rest is read off the wire into a
		// null sink
		w := t.writer(w)
		progress := t.progress(progress)

		if err = sendSerial(ctx, d.f, sb); err != nil {
			return 0, d.FatalError(err)
		}
		rsp, err := d.recvResponse(ctx, "read file", make([]byte, 512))
		if err != nil {
			return
		}
		if st := rsp[5]; st != 0 {
			// with an error, no data blocks follow
			if st == statusInvalidParameter {
				return 0, d.NonFatalError(devices.WithCode(codes.OutOfRange, fmt.Errorf("read file: offset %d is past the end of the file", offset)))
			}
			return 0, d.statusError("read file", st)
		}
		size := binary.BigEndian.Uint32(rsp[252:256])
		if sizeReceived != nil {
			t.deliver(func() { sizeReceived(size) })
		}
		if progress != nil {
			progress(0, size)
		}

		block := make([]byte, 512)
		var werr error
		for n < size {
			if _, err = readExact(ctx, d.f, 512, block); err != nil {
				return n, d.FatalError(err)
			}
			k := min(size-n, 512)
			if werr == nil {
				if _, werr = w.Write(block[:k]); werr != nil {
					// keep reading so the stream stays in step, but stop
					// delivering
					progress = nil
				}
			}
			n += k
			if progress != nil {
				progress(n, size)
			}
		}
		if werr != nil {
			return n, d.NonFatalError(werr)
		}
		return
	})
}

func (d *Device) WriteFile(ctx context.Context, req devices.WriteFileRequest, r io.Reader, progress devices.ProgressReportFunc) (res devices.WriteFileResult, err error) {
	if !d.ext.has(extCapFileOff) {
		return res, d.unsupported("write file")
	}
	if req.Truncate && req.Offset != 0 {
		return res, d.NonFatalError(invalidArgument("write file: truncate needs offset 0"))
	}
	if req.Atomic && !req.Truncate {
		return res, d.NonFatalError(invalidArgument("write file: atomic needs truncate"))
	}
	if (req.Truncate && !d.ext.has(extCapStat|extCapTruncate)) ||
		(req.Atomic && !d.ext.has(extCapMove)) ||
		(req.Verify && !d.ext.has(extCapCRC|extCapCRCLength)) {
		return res, d.unsupported("write file")
	}

	ctx, unlock, err := d.lockOp(ctx, "write file")
	if err != nil {
		return
	}
	defer unlock()

	target := req.Path
	if req.Atomic {
		dir, base := path.Split(req.Path)
		target = dir + "." + base + ".tmp"
	}

	if req.Truncate {
		// empty an existing file; PUT+EXT then writes it from the start
		var st devices.FileStat
		st, err = d.stat(ctx, target, false)
		if err == nil && st.Size > 0 && !st.IsDir() {
			err = d.truncate(ctx, target, 0)
		} else if devices.CodeOf(err) == codes.NotFound {
			err = nil
		}
		if err != nil {
			return
		}
	}

	h := crc32.NewIEEE()
	if _, err = d.putExt(ctx, target, req.Offset, req.Size, io.TeeReader(r, h), progress); err != nil {
		return
	}
	res.CRC32 = h.Sum32()

	if req.Verify {
		if req.Size > 0 {
			var crc []devices.FileCRC32Result
			crc, err = d.crc32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, []devices.FileCRC32File{{Path: target, Offset: req.Offset, Length: req.Size}})
			if err != nil {
				return
			}
			if c := crc[0]; c.Status != sni.FileCRC32Status_FileCRC32StatusOK || c.Length != req.Size || c.CRC32 != res.CRC32 {
				return res, d.NonFatalError(devices.WithCode(codes.DataLoss, fmt.Errorf(
					"write file: %s: the device's CRC-32 of the written range (status %v, %d bytes, %08x) does not match the data's (%d bytes, %08x)",
					target, c.Status, c.Length, c.CRC32, req.Size, res.CRC32)))
			}
		}
		res.Verified = true
	}

	if req.Atomic {
		if err = d.move(ctx, target, req.Path, true); err != nil {
			return
		}
	}
	return
}

// putExt is one PUT+EXT: size bytes from r written at offset. The caller
// holds the operation lock.
func (d *Device) putExt(ctx context.Context, p string, offset, size uint32, r io.Reader, progress devices.ProgressReportFunc) (n uint32, err error) {
	sb := newCommand(OpPUT, SpaceFILE, FlagEXT)
	if err = putPath(sb, p); err != nil {
		return 0, d.NonFatalError(err)
	}
	binary.BigEndian.PutUint32(sb[fileOffAt:], offset)
	binary.BigEndian.PutUint32(sb[252:], size)

	return transact(d, ctx, "write file", func(ctx context.Context, t *txn) (n uint32, err error) {
		r := t.reader(r)
		progress := t.progress(progress)
		if report := progress; report != nil {
			// sendSerialProgress counts the last block's padding
			progress = func(cur, total uint32) { report(min(cur, total), total) }
		}

		if err = sendSerial(ctx, d.f, sb); err != nil {
			return 0, d.FatalError(err)
		}
		rsp, err := d.recvResponse(ctx, "write file", make([]byte, 512))
		if err != nil {
			return
		}
		if st := rsp[5]; st != 0 {
			// the device expects the data blocks anyway, and discards them
			// (README.USB-Extensions.md section 6.2)
			if size > 0 {
				if _, err = sendSerialProgress(ctx, d.f, 512, size, zeroReader{}, nil); err != nil {
					return 0, d.FatalError(err)
				}
			}
			if st == statusInvalidParameter {
				return 0, d.NonFatalError(devices.WithCode(codes.OutOfRange, fmt.Errorf("write file: offset %d is past the end of the file", offset)))
			}
			return 0, d.statusError("write file", st)
		}
		// a failing reader must not leave the data phase short: the rest is
		// sent as zeros, and its error reported once the device is in step
		zr := &zeroOnError{r: r, size: size}
		if size > 0 {
			if n, err = sendSerialProgress(ctx, d.f, 512, size, zr, progress); err != nil {
				return n, d.FatalError(err)
			}
			n = size
		}
		// as after PUT: nothing in the transfer tells whether the device
		// kept up, so check it is still in step
		if _, err = d.infoIO(ctx, t); err != nil {
			return n, d.FatalError(fmt.Errorf("write file: device did not respond after writing %d bytes to %#v: %w", n, p, err))
		}
		if zr.err != nil {
			return zr.n, d.NonFatalError(fmt.Errorf("write file: reading the data: %w", zr.err))
		}
		return
	})
}

// zeroOnError reads size bytes from r, or if r fails first, zeros in place
// of the rest. err is r's error and n the bytes read before it.
type zeroOnError struct {
	r    io.Reader
	size uint32
	n    uint32
	err  error
}

func (z *zeroOnError) Read(p []byte) (int, error) {
	if z.err == nil {
		if z.n >= z.size {
			return 0, io.EOF
		}
		n, err := z.r.Read(p[:min(uint32(len(p)), z.size-z.n)])
		z.n += uint32(n)
		if err == nil || (err == io.EOF && n > 0) {
			return n, nil
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		z.err = err
		if n > 0 {
			return n, nil
		}
	}
	clear(p)
	return len(p), nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (d *Device) SetSRAMAutoSave(ctx context.Context, mode sni.SRAMAutoSaveMode) (enabled, overridden bool, err error) {
	var m byte
	switch mode {
	case sni.SRAMAutoSaveMode_SRAMAutoSaveFollowConfig:
		m = 2
	case sni.SRAMAutoSaveMode_SRAMAutoSaveDisable:
		m = 0
	case sni.SRAMAutoSaveMode_SRAMAutoSaveEnable:
		m = 1
	default:
		return false, false, d.NonFatalError(invalidArgument("unknown auto-save mode %v", mode))
	}
	state, err := d.sram(ctx, "set SRAM auto-save", m)
	return state&1 != 0, state&2 != 0, err
}

func (d *Device) SyncSRAM(ctx context.Context) error {
	_, err := d.sram(ctx, "sync SRAM", 3)
	return err
}

// sram sends $14 with mode, and returns the auto-save state byte.
func (d *Device) sram(ctx context.Context, op string, mode byte) (state byte, err error) {
	if !d.ext.has(extCapSRAM) {
		return 0, d.unsupported(op)
	}
	sb := newCommand(OpSRAM, SpaceFILE, FlagNONE)
	sb[7] = mode
	ctx, unlock, err := d.lockOp(ctx, op)
	if err != nil {
		return
	}
	defer unlock()
	rsp, err := d.simpleCommand(ctx, op, sb)
	if rsp != nil {
		state = rsp[6]
	}
	return
}
