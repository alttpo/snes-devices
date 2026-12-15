package fxpakpro

// The USB protocol extensions (sd2snes README.USB-Extensions.md): firmware
// that has them says so in its INFO response. This file reads those fields and
// holds what the extension opcodes share: building commands, reading their
// response blocks and turning status codes into errors.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/alttpo/snes-devices/devices"
	"google.golang.org/grpc/codes"
)

// ext_caps bits (INFO bytes 12-15)
const (
	extCapFilesystem uint32 = 1 << iota // $10-$13
	extCapFileEXT                       // EXT on GET, PUT and MV in the file space
	extCapSRAM                          // $14
	extCapWatch                         // $15-$18
)

// extInfo is what the firmware's INFO response says about the extensions.
// The zero value is firmware without them.
type extInfo struct {
	caps        uint32
	version     uint8
	maxWatchers int
	maxRegions  int
	maxCRC      uint32
}

func (e extInfo) has(cap uint32) bool { return e.caps&cap == cap }

// parseExtInfo reads the extension fields of an INFO response block.
func parseExtInfo(rsp []byte) (e extInfo) {
	e.caps = binary.BigEndian.Uint32(rsp[12:16])
	if e.caps == 0 {
		return extInfo{}
	}
	e.version = rsp[388]
	e.maxWatchers = int(rsp[389])
	e.maxRegions = int(binary.BigEndian.Uint16(rsp[390:392]))
	e.maxCRC = binary.BigEndian.Uint32(rsp[392:396])
	return
}

// knownExt remembers, by port name, the extensions each port's firmware has,
// so that Detect can report capabilities without opening the port.
var knownExt sync.Map // string -> extInfo

// frameBudget is about how many bytes per 60 Hz frame an FXPAK Pro can send
// (README.USB-Extensions.md section 7.2: 540 KB/s measured).
const frameBudget = 9 * 1024

// Status codes of the extension opcodes, besides FatFs FRESULT values $01-$13.
const (
	statusOK           = 0x00
	statusBadArgument  = 0x80
	statusNotAvailable = 0x81
	statusBusy         = 0x82
	statusRejected     = 0x83
)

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
