package devices

import (
	"context"
	"github.com/alttpo/snes-devices/protos/sni"
	"io"
	"net/url"
)

type Driver interface {
	Kind() string

	// Detect any present devices
	Detect() ([]DeviceDescriptor, error)

	Device(uri *url.URL) AutoCloseableDevice

	DeviceKey(uri *url.URL) string

	DisconnectAll()

	HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error)
}

type DeviceDescriptor struct {
	Uri                 url.URL
	DisplayName         string
	Kind                string
	Capabilities        []sni.DeviceCapability
	DefaultAddressSpace sni.AddressSpace
	System              string
}

// Device acts as an exclusive-access gateway to the subsystems of the SNES device
type Device interface {
	io.Closer
	DeviceControl
	DeviceMemory

	IsClosed() bool
}

type DeviceMemory interface {
	RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (bool, error)
	RequiresMemoryMappingForAddress(ctx context.Context, address AddressTuple) (bool, error)
	MultiReadMemory(ctx context.Context, reads ...MemoryReadRequest) ([]MemoryReadResponse, error)
	MultiWriteMemory(ctx context.Context, writes ...MemoryWriteRequest) ([]MemoryWriteResponse, error)
}

type MemoryReadRequest struct {
	RequestAddress AddressTuple

	Size int
}

type MemoryReadResponse struct {
	RequestAddress AddressTuple
	DeviceAddress  AddressTuple

	Data []byte
}

type MemoryWriteRequest struct {
	RequestAddress AddressTuple

	Data []byte
}

type MemoryWriteResponse struct {
	RequestAddress AddressTuple
	DeviceAddress  AddressTuple

	Size int
}

type DeviceControl interface {
	ResetSystem(ctx context.Context) error
	ResetToMenu(ctx context.Context) error

	PauseUnpause(ctx context.Context, pausedState bool) (bool, error)
	PauseToggle(ctx context.Context) error
}

type DeviceFilesystem interface {
	ReadDirectory(ctx context.Context, path string) ([]DirEntry, error)
	MakeDirectory(ctx context.Context, path string) error
	RemoveFile(ctx context.Context, path string) error
	RenameFile(ctx context.Context, path, newFilename string) error
	PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress ProgressReportFunc) (n uint32, err error)
	GetFile(ctx context.Context, path string, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (size uint32, err error)
	BootFile(ctx context.Context, path string) error
}

type DirEntry struct {
	Name string
	Type sni.DirEntryType

	// The fields below are nil when the device does not report them; each
	// has its sni.DirEntry counterpart and DeviceCapability.

	// Size is the file's size in bytes, 0 for a directory.
	Size *uint32
	// FatDate is the last-modified date in FAT format.
	FatDate *uint32
	// FatTime is the last-modified time of day in FAT format.
	FatTime *uint32
	// FatAttributes are the FAT attribute bits.
	FatAttributes *uint32
}

// DirEntryFromProto converts a gRPC directory entry.
func DirEntryFromProto(e *sni.DirEntry) DirEntry {
	return DirEntry{
		Name:          e.GetName(),
		Type:          e.GetType(),
		Size:          e.Size,
		FatDate:       e.FatDate,
		FatTime:       e.FatTime,
		FatAttributes: e.FatAttributes,
	}
}

// Proto converts the entry for gRPC.
func (e DirEntry) Proto() *sni.DirEntry {
	return &sni.DirEntry{
		Name:          e.Name,
		Type:          e.Type,
		Size:          e.Size,
		FatDate:       e.FatDate,
		FatTime:       e.FatTime,
		FatAttributes: e.FatAttributes,
	}
}

type ProgressReportFunc func(current uint32, total uint32)
type SizeReceivedFunc func(size uint32)

type DeviceInfo interface {
	FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error)
}

type DeviceNWA interface {
	NWACommand(ctx context.Context, cmd string, args string, binaryArg []byte) (asciiReply []map[string]string, binaryReply []byte, err error)
}

// DeviceMemoryWatch is implemented by devices that can read memory by
// themselves each time an SNES-side counter byte reaches a chosen value, and
// send it unprompted (DeviceCapability WatchMemory).
type DeviceMemoryWatch interface {
	// WatchInfo reports the device's watch limits, which all clients of the
	// device share.
	WatchInfo(ctx context.Context) (WatchInfo, error)

	// WatchMemory registers a watch and calls deliver for every event until
	// ctx ends (returning nil), deliver fails (returning its error), or the
	// device is lost. deliver is called from one goroutine at a time.
	WatchMemory(ctx context.Context, watch MemoryWatch, deliver func(MemoryWatchEvent) error) error
}

type WatchInfo struct {
	// MaxWatchers is how many distinct (Counter, CounterBits, CounterPhase)
	// combinations can be watched at once. Watches that share one share a
	// watcher on the device.
	MaxWatchers int
	// MaxRegions is how many regions of up to 256 bytes all watches together
	// can read, after reads that overlap or touch are combined.
	MaxRegions int
	// FrameBudget is about how many bytes per frame the device can send, for
	// all watches that fire on the same frame and other memory requests
	// together. Beyond it, events are skipped.
	FrameBudget int
}

// MemoryWatch fires whenever (counter & ((1 << CounterBits) - 1)) ==
// CounterPhase becomes true for the byte at Counter, or with CounterBits 0
// whenever the byte changes, and reads Reads.
type MemoryWatch struct {
	Counter      AddressTuple
	CounterBits  uint8
	CounterPhase uint8
	Reads        []MemoryReadRequest
}

type MemoryWatchEvent struct {
	// Counter is the counter value that fired the watch.
	Counter uint8
	// Skipped counts matching counter values missed since the previous
	// event.
	Skipped uint32
	// Responses are the reads, in request order.
	Responses []MemoryReadResponse
}

// DeviceSRAM is implemented by devices that let the host turn SRAM auto-save
// off and save SRAM on request (DeviceCapability SRAMControl).
type DeviceSRAM interface {
	// SetSRAMAutoSave overrides SRAM auto-save, and reports the resulting
	// state.
	SetSRAMAutoSave(ctx context.Context, mode sni.SRAMAutoSaveMode) (enabled, overridden bool, err error)

	// SyncSRAM writes the running game's SRAM to its save file now.
	SyncSRAM(ctx context.Context) error
}

// DeviceFilesystemExt is implemented by devices with the extended file
// operations. A device may have only some of them: each needs its own
// DeviceCapability (StatFile, MoveFile, FileCRC32 and so on; see sni.proto),
// and fails with Unimplemented without it.
//
// Errors carry gRPC codes: NotFound for a missing file or folder,
// AlreadyExists, FailedPrecondition for a read-only entry or a device that
// cannot serve files now, InvalidArgument and OutOfRange for bad arguments,
// Unavailable while MSU-1 is streaming, and DataLoss for a failed verify.
type DeviceFilesystemExt interface {
	// StatFile describes a file or folder; "/" is the root folder. With
	// freeSpace it also reports the card's size and free space, which can
	// take several seconds the first time after the card is mounted.
	StatFile(ctx context.Context, path string, freeSpace bool) (FileStat, error)

	// MoveFile moves or renames a file or folder; the destination folder
	// must exist. With replace an existing destination file is removed first.
	MoveFile(ctx context.Context, path, newPath string, replace bool) error

	// SetFileInfo sets a file's or folder's time and attributes.
	SetFileInfo(ctx context.Context, path string, info SetFileInfo) error

	// TruncateFile shortens a file to size bytes.
	TruncateFile(ctx context.Context, path string, size uint32) error

	// FileCRC32 computes, on the device, the sizes and CRC-32s (as zlib's
	// crc32) of files, or with sni.FileCRC32Mode_FileCRC32ModeKey their quick
	// keys. It returns one result per file, in order; a file that cannot be
	// hashed gets a status in its result, not an error.
	FileCRC32(ctx context.Context, mode sni.FileCRC32Mode, files []FileCRC32File) ([]FileCRC32Result, error)

	// ReadFile writes length bytes of a file, from offset, to w; length 0
	// means to the end of the file. sizeReceived, if not nil, gets the number
	// of bytes that will be delivered first; progress, if not nil, gets the
	// bytes delivered so far and that number.
	ReadFile(ctx context.Context, path string, offset, length uint32, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (n uint32, err error)

	// WriteFile writes req.Size bytes from r to a file. progress, if not nil,
	// gets the bytes sent so far.
	WriteFile(ctx context.Context, req WriteFileRequest, r io.Reader, progress ProgressReportFunc) (WriteFileResult, error)
}

// FileStat describes a file or folder.
type FileStat struct {
	// Size is the file size in bytes; 0 for a folder.
	Size uint32
	// FatDate and FatTime are the FAT date and time of the last
	// modification, local time.
	FatDate uint16
	FatTime uint16
	// FatAttributes are the FAT attributes: $01 read-only, $02 hidden,
	// $04 system, $10 folder, $20 archive.
	FatAttributes uint8

	// with freeSpace:
	ClusterBytes  uint32
	TotalClusters uint32
	FreeClusters  uint32
}

func (s FileStat) IsDir() bool { return s.FatAttributes&0x10 != 0 }

// FileCRC32File is a file for DeviceFilesystemExt.FileCRC32: Length bytes
// at most from Offset, 0 meaning to the end of the file. A range that runs
// past the end stops there. Key mode needs Offset and Length 0.
type FileCRC32File struct {
	Path   string
	Offset uint32
	Length uint32
}

// FileCRC32Result is one file's result of DeviceFilesystemExt.FileCRC32.
// The fields after Status are set only with sni.FileCRC32Status_FileCRC32StatusOK.
type FileCRC32Result struct {
	Status sni.FileCRC32Status
	// Size is the file's size; in key mode its body's.
	Size uint32
	// Offset and Length are the bytes hashed (file mode).
	Offset uint32
	Length uint32
	CRC32  uint32
	// Header is the header key mode left out of the body.
	Header sni.FileCRC32Header
}

type SetFileInfo struct {
	SetTime bool
	FatDate uint16
	FatTime uint16
	// SetAttr changes the attributes FatAttributesMask selects ($01, $02,
	// $04, $20) to their values in FatAttributes.
	SetAttr           bool
	FatAttributes     uint8
	FatAttributesMask uint8
}

type WriteFileRequest struct {
	Path string
	// Offset is where the data goes; it may not be past the end of the file.
	// A missing file is created.
	Offset uint32
	// Size is how many bytes will be written.
	Size uint32
	// Truncate creates the file, or empties it if it exists, first. It needs
	// Offset 0.
	Truncate bool
	// Atomic writes to a temporary file in the same folder and moves it over
	// Path once complete (and, with Verify, checked), so Path never holds a
	// partial file. It needs Truncate.
	Atomic bool
	// Verify checks the written range against a CRC-32 the device computes.
	Verify bool
}

type WriteFileResult struct {
	// CRC32 is the CRC-32 of the data written.
	CRC32 uint32
	// Verified is set when the device's CRC-32 of the written range matched.
	Verified bool
}
