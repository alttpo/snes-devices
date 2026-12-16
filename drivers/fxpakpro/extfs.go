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
		FDate:         binary.BigEndian.Uint16(rsp[10:12]),
		FTime:         binary.BigEndian.Uint16(rsp[12:14]),
		Attr:          rsp[14],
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
	if info.AttrMask&^0x27 != 0 {
		return d.NonFatalError(invalidArgument("attribute mask $%02X: only $01, $02, $04 and $20 can be set", info.AttrMask))
	}
	sb := newCommand(OpSETINFO, SpaceFILE, FlagNONE)
	if err := putPath(sb, p); err != nil {
		return d.NonFatalError(err)
	}
	if info.SetTime {
		sb[8] |= 1
		binary.BigEndian.PutUint16(sb[9:], info.FDate)
		binary.BigEndian.PutUint16(sb[11:], info.FTime)
	}
	if info.SetAttr {
		sb[8] |= 2
		sb[13] = info.Attr & info.AttrMask
		sb[14] = info.AttrMask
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

func (d *Device) FileCRC32(ctx context.Context, p string, offset, length uint32) (crc uint32, n uint32, err error) {
	if !d.ext.has(extCapCRC) {
		return 0, 0, d.unsupported("crc32")
	}
	ctx, unlock, err := d.lockOp(ctx, "crc32")
	if err != nil {
		return
	}
	defer unlock()
	return d.crc32(ctx, p, offset, length)
}

// crc32 is FileCRC32 with the operation lock held.
func (d *Device) crc32(ctx context.Context, p string, offset, length uint32) (crc uint32, n uint32, err error) {
	// toEnd: hash to the end of the file, with the command's length 0, which
	// every $10 CRC understands; a range that stops short needs its length
	toEnd := length == 0
	if d.ext.has(extCapStat) {
		// check the range first, for clearer errors
		var st devices.FileStat
		if st, err = d.stat(ctx, p, false); err != nil {
			return
		}
		if st.IsDir() {
			return 0, 0, d.NonFatalError(devices.WithCode(codes.NotFound, fmt.Errorf("crc32: %s is a folder", p)))
		}
		if offset > st.Size {
			return 0, 0, d.NonFatalError(devices.WithCode(codes.OutOfRange, fmt.Errorf("crc32: offset %d is past the end of the file (%d bytes)", offset, st.Size)))
		}
		if length == 0 {
			length = st.Size - offset
		} else if uint64(offset)+uint64(length) > uint64(st.Size) {
			return 0, 0, d.NonFatalError(devices.WithCode(codes.OutOfRange, fmt.Errorf("crc32: %d bytes from %d run past the end of the file (%d bytes)", length, offset, st.Size)))
		}
		if length == 0 {
			return 0, 0, nil
		}
		toEnd = offset+length == st.Size
	}
	if !toEnd && !d.ext.has(extCapCRCLength) {
		return 0, 0, d.unsupported("crc32 of a range that stops before the end of the file")
	}

	// $10 CRC (sd2snes+'s layout): the device reads for about 100 ms per
	// command and says where to resume. The register starts fresh at offset:
	// $FFFFFFFF is zlib's initial register.
	off, reg := offset, uint32(0xFFFFFFFF)
	for {
		sb := newCommand(OpCRC, SpaceFILE, FlagNONE)
		if err = putPath(sb, p); err != nil {
			return 0, 0, d.NonFatalError(err)
		}
		binary.BigEndian.PutUint32(sb[8:], off)
		binary.BigEndian.PutUint32(sb[12:], reg)
		if !toEnd {
			binary.BigEndian.PutUint32(sb[252:], length-(off-offset))
		}
		var rsp []byte
		if rsp, err = d.simpleCommand(ctx, "crc32", sb); err != nil {
			return 0, 0, err
		}
		switch {
		case rsp[6] >= 1:
			e := rsp[16:28]
			switch e[0] {
			case 0:
				n = length
				if toEnd {
					// the file's size, as the device saw it
					size := binary.BigEndian.Uint32(e[4:8])
					if size < offset {
						return 0, 0, d.FatalError(fmt.Errorf("crc32: the device hashed from %d of a %d-byte file", offset, size))
					}
					n = size - offset
				}
				return binary.BigEndian.Uint32(e[8:12]), n, nil
			case 1:
				return 0, 0, d.NonFatalError(devices.WithCode(codes.NotFound, fmt.Errorf("crc32: %s could not be opened", p)))
			default:
				return 0, 0, d.NonFatalError(fmt.Errorf("crc32: reading %s failed, or offset %d is past its end", p, offset))
			}
		case rsp[7] == 1:
			next := binary.BigEndian.Uint32(rsp[8:12])
			if next <= off || (!toEnd && next-offset > length) {
				return 0, 0, d.FatalError(fmt.Errorf("crc32: the device resumes at %d after %d", next, off))
			}
			off, reg = next, binary.BigEndian.Uint32(rsp[12:16])
		default:
			return 0, 0, d.FatalError(fmt.Errorf("crc32: the device finished no path and none in part"))
		}
	}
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
		(req.Verify && !d.ext.has(extCapCRC)) {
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
		var crc uint32
		if crc, _, err = d.crc32(ctx, target, req.Offset, req.Size); err != nil {
			return
		}
		if req.Size > 0 && crc != res.CRC32 {
			return res, d.NonFatalError(devices.WithCode(codes.DataLoss, fmt.Errorf(
				"write file: %s: the device's CRC-32 %08x of the written range does not match the data's %08x",
				target, crc, res.CRC32)))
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
