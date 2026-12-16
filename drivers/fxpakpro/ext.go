package fxpakpro

// The USB protocol extensions (sd2snes README.USB-Extensions.md): firmware
// that has them says so in its INFO response. This file reads those fields and
// holds what the extension opcodes share: building commands, reading their
// response blocks and turning status codes into errors.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// ext_caps bits (INFO+EXT record $01; README.USB-Extensions.md section 4.1).
// Bits 0-4 are features sd2snes+ also has.
const (
	extCapCRC        uint64 = 1 << iota // $10 CRC
	extCapCRCLength                     // $10 CRC: length at 252
	extCapCRCKey                        // $10 CRC: sd2snes+'s key mode
	extCapFileOff                       // GET+EXT and PUT+EXT in the file space: offset at 248
	extCapFileLen                       // GET+EXT: a non-zero length is a maximum
	extCapMove                          // MV+EXT
	extCapStat                          // $11 STAT
	extCapStatVolume                    // $11 STAT+EXT: volume size and free space
	extCapTruncate                      // $12 TRUNCATE
	extCapSetInfo                       // $13 SETINFO
	extCapSRAM                          // $14 SRAM
	extCapWatch                         // $15-$18 watch sessions
	extCapBreak                         // BREAK resets command state
)

// extCapsFor is the ext_caps bits each capability that depends on the
// extensions needs.
var extCapsFor = map[sni.DeviceCapability]uint64{
	sni.DeviceCapability_WatchMemory:       extCapWatch,
	sni.DeviceCapability_SRAMControl:       extCapSRAM,
	sni.DeviceCapability_StatFile:          extCapStat,
	sni.DeviceCapability_StatFileFreeSpace: extCapStat | extCapStatVolume,
	sni.DeviceCapability_MoveFile:          extCapMove,
	sni.DeviceCapability_SetFileInfo:       extCapSetInfo,
	sni.DeviceCapability_TruncateFile:      extCapTruncate,
	sni.DeviceCapability_FileCRC32:         extCapCRC,
	sni.DeviceCapability_FileCRC32Length:   extCapCRC | extCapCRCLength,
	sni.DeviceCapability_FileCRC32Key:      extCapCRC | extCapCRCKey,
	sni.DeviceCapability_ReadFile:          extCapFileOff,
	sni.DeviceCapability_ReadFileLength:    extCapFileOff | extCapFileLen,
	sni.DeviceCapability_WriteFile:         extCapFileOff,
}

// extInfo is what the firmware's INFO+EXT reply says about the extensions.
// The zero value is firmware without them.
type extInfo struct {
	caps        uint64
	version     uint8
	maxWatchers int
	maxRegions  int

	// lsFlags are the LS file-info flags the firmware understands. Unlike
	// the rest, they come from the plain INFO's version (lsFlagsForVersion).
	lsFlags uint8
}

func (e extInfo) has(cap uint64) bool { return e.caps&cap == cap }

// extInfoMark is at bytes 16-23 of the reply to INFO+EXT. Firmware without
// the extensions ignores EXT on INFO and sends a plain INFO, whose bytes
// 16-23 start the current file name: '/' or NUL, never this.
const extInfoMark = "USBA-EXT"

// The reply's record areas, [start, end), read in this order
// (README.USB-Extensions.md section 4.1).
var extInfoAreas = [2][2]int{{24, 252}, {388, 512}}

// INFO+EXT record tags. Each holds an unsigned big-endian integer, 1 to 8
// bytes wide.
const (
	extTagCaps        = 0x01
	extTagVersion     = 0x02
	extTagMaxWatchers = 0x03
	extTagMaxRegions  = 0x04
)

// extInfoRecords calls f with each record's tag and payload, area 1 then
// area 2. Tag 0 ends an area; a record that would run past its area's end
// ends it too, unread.
func extInfoRecords(rsp []byte, f func(tag byte, payload []byte)) {
	for _, a := range extInfoAreas {
		for p := a[0]; p < a[1] && rsp[p] != 0; {
			if p+2 > a[1] || p+2+int(rsp[p+1]) > a[1] {
				break
			}
			n := int(rsp[p+1])
			f(rsp[p], rsp[p+2:p+2+n])
			p += 2 + n
		}
	}
}

// newExtInfoCommand is INFO+EXT (README.USB-Extensions.md section 4).
func newExtInfoCommand() []byte {
	return newCommand(OpINFO, SpaceSNES, FlagEXT)
}

// parseExtInfo reads the reply to INFO+EXT: the zero value when it is a
// plain INFO (no marker).
func parseExtInfo(rsp []byte) (e extInfo) {
	if len(rsp) < 512 || string(rsp[16:24]) != extInfoMark {
		return extInfo{}
	}
	extInfoRecords(rsp, func(tag byte, p []byte) {
		v, ok := extRecordInt(p)
		if !ok {
			return
		}
		switch tag {
		case extTagCaps:
			e.caps = v
		case extTagVersion:
			e.version = uint8(min(v, 0xFF))
		case extTagMaxWatchers:
			e.maxWatchers = int(min(v, 1<<16))
		case extTagMaxRegions:
			e.maxRegions = int(min(v, 1<<16))
		}
	})
	// watch sessions are unusable without their limits
	if e.maxWatchers == 0 || e.maxRegions == 0 {
		e.caps &^= extCapWatch
	}
	return
}

// extRecordInt reads an integer record's payload: big-endian, 1 to 8 bytes.
func extRecordInt(p []byte) (v uint64, ok bool) {
	if len(p) < 1 || len(p) > 8 {
		return 0, false
	}
	for _, b := range p {
		v = v<<8 | uint64(b)
	}
	return v, true
}

// knownExt remembers, by port name, the extensions each port's firmware has,
// so that Detect can report capabilities without opening the port.
var knownExt sync.Map // string -> extInfo

// frameBudget is about how many bytes per 60 Hz frame an FXPAK Pro can send
// (README.USB-Extensions.md section 5.1: 540 KB/s measured).
const frameBudget = 9 * 1024

// Status codes of the extension opcodes, besides FatFs FRESULT values $01-$13.
const (
	statusOK           = 0x00
	statusBadArgument  = 0x80
	statusNotAvailable = 0x81
	statusBusy         = 0x82
	statusRejected     = 0x83

	// FR_INVALID_PARAMETER: GET/PUT+EXT with an offset past the end of the
	// file (as sd2snes+'s FILEOFF answers it)
	statusInvalidParameter = 0x13
)

// fileOffAt is where GET/PUT+EXT carry their offset (sd2snes+'s
// NB_USB_FILEOFF_AT): bytes 248-251, big-endian.
const fileOffAt = 248

var fresultNames = [...]string{
	"FR_OK", "FR_DISK_ERR", "FR_INT_ERR", "FR_NOT_READY", "FR_NO_FILE", "FR_NO_PATH", "FR_INVALID_NAME",
	"FR_DENIED", "FR_EXIST", "FR_INVALID_OBJECT", "FR_WRITE_PROTECTED", "FR_INVALID_DRIVE", "FR_NOT_ENABLED",
	"FR_NO_FILESYSTEM", "FR_MKFS_ABORTED", "FR_TIMEOUT", "FR_LOCKED", "FR_NOT_ENOUGH_CORE",
	"FR_TOO_MANY_OPEN_FILES", "FR_INVALID_PARAMETER",
}

// extStatus is a nonzero status code of an extension opcode.
type extStatus uint8

func (s extStatus) Error() string {
	switch s {
	case statusBadArgument:
		return "BAD_ARGUMENT"
	case statusNotAvailable:
		return "NOT_AVAILABLE"
	case statusBusy:
		return "BUSY"
	case statusRejected:
		return "REJECTED"
	}
	if int(s) < len(fresultNames) {
		return fresultNames[s]
	}
	return fmt.Sprintf("status $%02X", uint8(s))
}

// code is the gRPC code for the status.
func (s extStatus) code() codes.Code {
	switch s {
	case 4, 5: // FR_NO_FILE, FR_NO_PATH
		return codes.NotFound
	case 8: // FR_EXIST
		return codes.AlreadyExists
	case 6, 19, statusBadArgument: // FR_INVALID_NAME, FR_INVALID_PARAMETER
		return codes.InvalidArgument
	case 3, 7, 10, 12, 13, 16, statusNotAvailable: // FR_NOT_READY, FR_DENIED, FR_WRITE_PROTECTED, FR_NOT_ENABLED, FR_NO_FILESYSTEM, FR_LOCKED
		return codes.FailedPrecondition
	case 18: // FR_TOO_MANY_OPEN_FILES
		return codes.ResourceExhausted
	case statusBusy:
		return codes.Unavailable
	case statusRejected:
		return codes.Aborted
	}
	return codes.Internal
}

// statusError is the non-fatal error for a nonzero status: the command was
// answered properly, so the device is still in step.
func (d *Device) statusError(op string, st uint8) error {
	s := extStatus(st)
	return d.NonFatalError(devices.WithCode(s.code(), fmt.Errorf("%s: %w", op, s)))
}

// errUnsupported is returned for an extension the firmware does not have.
var errUnsupported = errors.New("the device's firmware does not support this USB protocol extension")

func (d *Device) unsupported(op string) error {
	return d.NonFatalError(devices.WithCode(codes.Unimplemented, fmt.Errorf("%s: %w", op, errUnsupported)))
}

func invalidArgument(format string, a ...any) error {
	return devices.WithCode(codes.InvalidArgument, fmt.Errorf(format, a...))
}

// newCommand returns a 512-byte command block.
func newCommand(op opcode, sp space, flags server_flags) []byte {
	sb := make([]byte, 512)
	sb[0], sb[1], sb[2], sb[3] = 'U', 'S', 'B', 'A'
	sb[4] = byte(op)
	sb[5] = byte(sp)
	sb[6] = byte(flags)
	return sb
}

// putPath writes a NUL-terminated path at byte 256 of a command block.
func putPath(sb []byte, path string) error {
	if len(path) > 255 {
		return invalidArgument("path is longer than 255 bytes")
	}
	for i := 0; i < len(path); i++ {
		if path[i] == 0 {
			return invalidArgument("path contains a NUL byte")
		}
	}
	copy(sb[256:], path)
	sb[256+len(path)] = 0
	return nil
}

// simpleCommand sends a 512-byte command that has a response block and no
// data phase, and returns the response. A nonzero status is returned as a
// non-fatal error along with the response. The caller holds the operation
// lock.
func (d *Device) simpleCommand(ctx context.Context, op string, sb []byte) (rsp []byte, err error) {
	return transact(d, ctx, op, func(ctx context.Context, _ *txn) (rsp []byte, err error) {
		if err = sendSerial(ctx, d.f, sb); err != nil {
			return nil, d.FatalError(err)
		}
		rsp = make([]byte, 512)
		if rsp, err = d.recvResponse(ctx, op, rsp); err != nil {
			return
		}
		if st := rsp[5]; st != 0 {
			return rsp, d.statusError(op, st)
		}
		return
	})
}

// recvResponse reads a response block into rsp and checks its header.
func (d *Device) recvResponse(ctx context.Context, op string, rsp []byte) ([]byte, error) {
	if err := recvSerial(ctx, d.f, rsp, 512); err != nil {
		return nil, d.FatalError(fmt.Errorf("%s: %w", op, err))
	}
	if string(rsp[0:4]) != "USBA" {
		tracef("%s: bad response block: % x\n", op, rsp[:512])
		return nil, d.FatalError(fmt.Errorf("%s: response block does not start with USBA: % x", op, rsp[:8]))
	}
	if rsp[4] != byte(OpRESPONSE) {
		return nil, d.FatalError(fmt.Errorf("%s: wrong opcode in response block: $%02x", op, rsp[4]))
	}
	return rsp, nil
}
