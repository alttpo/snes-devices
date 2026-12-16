package fxpakpro

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"strconv"
	"strings"
)

// LS file-info flags: command byte 7 asks sd2snes v1.12.0 and later to put
// these fields, in this order and little-endian, between each entry's type
// byte and its name (usbinterface.c, USBINT_FI_FLAGS_*). Older firmware
// ignores the byte and sends type and name only.
const (
	lsFlagSize uint8 = 1 << iota // u32 file size
	lsFlagDate                   // u16 FAT date
	lsFlagTime                   // u16 FAT time
	lsFlagAttr                   // u8 FAT attributes

	lsFlagsAll = lsFlagSize | lsFlagDate | lsFlagTime | lsFlagAttr
)

// lsFlagsFor is the LS flag each ReadDirectory field capability needs.
var lsFlagsFor = map[sni.DeviceCapability]uint8{
	sni.DeviceCapability_ReadDirectoryFileSize:       lsFlagSize,
	sni.DeviceCapability_ReadDirectoryFileDate:       lsFlagDate,
	sni.DeviceCapability_ReadDirectoryFileTime:       lsFlagTime,
	sni.DeviceCapability_ReadDirectoryFileAttributes: lsFlagAttr,
}

// lsFlagsForVersion returns the LS flags the firmware whose INFO version is
// v understands: all of them from 1.12.0 on. Release builds report their
// version as "1.12.0"; a leading "v" and anything after the minor number are
// allowed. Versions that do not parse (SNAPSHOT builds, emulators) get none.
func lsFlagsForVersion(v string) uint8 {
	v = strings.TrimPrefix(v, "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return 0
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0
	}
	// the minor number may be followed by a suffix, as in "12-next"
	minorS := parts[1]
	if n := strings.IndexFunc(minorS, func(r rune) bool { return r < '0' || r > '9' }); n >= 0 {
		minorS = minorS[:n]
	}
	minor, err := strconv.Atoi(minorS)
	if err != nil {
		return 0
	}
	if major > 1 || (major == 1 && minor >= 12) {
		return lsFlagsAll
	}
	return 0
}

func (d *Device) listFiles(ctx context.Context, path string) (files []devices.DirEntry, err error) {
	sb := make([]byte, 512)
	sb[0], sb[1], sb[2], sb[3] = byte('U'), byte('S'), byte('B'), byte('A')
	sb[4] = byte(OpLS)
	sb[5] = byte(SpaceFILE)
	sb[6] = byte(FlagNONE)
	lsFlags := d.ext.lsFlags
	sb[7] = lsFlags

	n := copy(sb[256:], path)
	binary.BigEndian.PutUint32(sb[252:], uint32(n))

	ctx, unlock, err := d.lockOp(ctx, "ls")
	if err != nil {
		return
	}
	defer unlock()

	files, err = transact(d, ctx, "ls", func(ctx context.Context, _ *txn) (files []devices.DirEntry, err error) {
		// send the data to the USB port:
		err = sendSerialChunked(ctx, d.f, 512, sb)
		if err != nil {
			err = d.FatalError(err)
			return
		}

		// await the first response packet for error status:
		err = recvSerial(ctx, d.f, sb, 512)
		if err != nil {
			err = d.FatalError(err)
			return
		}

		if sb[0] != 'U' || sb[1] != 'S' || sb[2] != 'B' || sb[3] != 'A' {
			files, err = nil, fmt.Errorf("ls: fxpakpro response packet does not contain USBA header")
			err = d.FatalError(err)
			return
		}

		// fxpakpro `ls` command always returns 1 for size:
		if size := binary.BigEndian.Uint32(sb[252:256]); size != 1 {
			files, err = nil, fmt.Errorf("ls: fxpakpro response size actual %d, expected 1", size)
			err = d.FatalError(err)
			return
		}
		if sb[4] != byte(OpRESPONSE) {
			files, err = nil, fmt.Errorf("ls: wrong opcode in response packet; got $%02x", sb[4])
			err = d.FatalError(err)
			return
		}
		if ec := sb[5]; ec != 0 {
			// The firmware moves to HANDLE_DAT for LS whether or not f_opendir
			// succeeded, and its data handler still emits one block holding the 0xFF
			// terminator on the error path (usbinterface.c, USBINT_SERVER_OPCODE_LS
			// in both usbint_handler_cmd and usbint_handler_dat). Returning without
			// consuming that block leaves it in the pipe, so the next command reads
			// it as its response header and every command after this one is out of
			// step. Because this error is non-fatal, SNI would otherwise keep using
			// the desynced connection rather than reconnecting -- listing a
			// directory that does not exist is routine, so this is easy to hit.
			listErr := fmt.Errorf("ls: failed to list for path %#v: %w", path, fxpakproError(ec))
			if derr := drainListingTerminator(ctx, d); derr != nil {
				// the stream is now of unknown alignment; force a reconnect:
				files, err = nil, d.FatalError(
					fmt.Errorf("%w (draining the terminating block failed: %v)", listErr, derr))
				return
			}
			files, err = nil, d.NonFatalError(listErr)
			return
		}

		files = make([]devices.DirEntry, 0, 10)

	recvLoop:
		for {
			iterCtx, iterCancel := context.WithTimeout(ctx, safeTimeout)
			err = recvSerial(iterCtx, d.f, sb, 512)
			iterCancel()
			if err != nil {
				err = d.FatalError(err)
				return
			}

			i := 0
			for i < 512 {
				// FF means no more data expected:
				if sb[i] == 0xFF {
					break recvLoop
				}
				// 2 means more data expected in the next packet:
				if sb[i] == 2 {
					continue recvLoop
				}

				file := devices.DirEntry{
					Name: "",
					Type: 0,
				}

				// 0 for directory, 1 for file
				if sb[i] == 0 {
					file.Type = sni.DirEntryType_Directory
				} else if sb[i] == 1 {
					file.Type = sni.DirEntryType_File
				}
				i++

				// the fields asked for in byte 7, in flag order:
				if i+lsFieldsLen(lsFlags) > 512 {
					return nil, fmt.Errorf("ls: invalid response packet format")
				}
				if lsFlags&lsFlagSize != 0 {
					v := binary.LittleEndian.Uint32(sb[i:])
					file.Size = &v
					i += 4
				}
				if lsFlags&lsFlagDate != 0 {
					v := uint32(binary.LittleEndian.Uint16(sb[i:]))
					file.FatDate = &v
					i += 2
				}
				if lsFlags&lsFlagTime != 0 {
					v := uint32(binary.LittleEndian.Uint16(sb[i:]))
					file.FatTime = &v
					i += 2
				}
				if lsFlags&lsFlagAttr != 0 {
					v := uint32(sb[i])
					file.FatAttributes = &v
					i++
				}

				// read filename with 0-terminator:
				start := i
				for i < 512 && sb[i] != 0 {
					i++
				}
				if i >= 512 {
					return nil, fmt.Errorf("ls: invalid response packet format")
				}
				file.Name = string(sb[start:i])
				i++

				files = append(files, file)
			}
			if i == 512 {
				if sb[i-1] != 0 {
					return nil, fmt.Errorf("ls: malformed packet")
				}
				continue recvLoop
			}
		}

		return
	})
	return
}

// lsFieldsLen is how many bytes the fields of flags add to each entry.
func lsFieldsLen(flags uint8) (n int) {
	if flags&lsFlagSize != 0 {
		n += 4
	}
	if flags&lsFlagDate != 0 {
		n += 2
	}
	if flags&lsFlagTime != 0 {
		n += 2
	}
	if flags&lsFlagAttr != 0 {
		n++
	}
	return
}

// drainListingTerminator consumes the data block the firmware sends after a
// failed LS, so the stream stays aligned for the next command. The error path
// emits a single block starting with the 0xFF terminator, but scan the whole
// block and allow a few of them rather than assuming, so an unexpected shape
// still leaves the stream aligned rather than silently off by one.
func drainListingTerminator(ctx context.Context, d *Device) (err error) {
	const maxBlocks = 4

	sb := make([]byte, 512)
	for block := 0; block < maxBlocks; block++ {
		iterCtx, iterCancel := context.WithTimeout(ctx, safeTimeout)
		err = recvSerial(iterCtx, d.f, sb, 512)
		iterCancel()
		if err != nil {
			return fmt.Errorf("ls: reading terminating block %d: %w", block, err)
		}
		for i := 0; i < 512; i++ {
			if sb[i] == 0xFF {
				return nil
			}
		}
	}
	return fmt.Errorf("ls: no terminator in %d blocks after a failed listing", maxBlocks)
}
