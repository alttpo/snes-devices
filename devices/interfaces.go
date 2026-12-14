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
}

type ProgressReportFunc func(current uint32, total uint32)
type SizeReceivedFunc func(size uint32)

type DeviceInfo interface {
	FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error)
}

type DeviceNWA interface {
	NWACommand(ctx context.Context, cmd string, args string, binaryArg []byte) (asciiReply []map[string]string, binaryReply []byte, err error)
}

// DeviceRemex is implemented by devices that speak the Remex (Retro Memory
// Extensions) protocol.
type DeviceRemex interface {
	// RemexInfo reports the device's protocol version, limits and SRAM
	// auto-save state.
	RemexInfo(ctx context.Context) (RemexInfo, error)

	// WatchMemory registers a watch and calls deliver for every event until
	// ctx ends (returning nil), deliver fails (returning its error), or the
	// device is lost. deliver is called from one goroutine at a time.
	WatchMemory(ctx context.Context, watch MemoryWatch, deliver func(MemoryWatchEvent) error) error

	// WatchMemorySet is WatchMemory for a stored region set: each event
	// carries the set's data, one slice per region.
	WatchMemorySet(ctx context.Context, watch MemorySetWatch, deliver func(MemorySetWatchEvent) error) error

	// ClearWatches ends every running WatchMemory, which then returns an
	// Aborted error.
	ClearWatches(ctx context.Context) error

	// DefineMemorySet stores a region set on the device.
	DefineMemorySet(ctx context.Context, regions []MemoryReadRequest) (MemorySet, error)
	// ListMemorySets lists the stored region sets in ID order.
	ListMemorySets(ctx context.Context) ([]MemorySet, error)
	// FreeMemorySet frees a stored region set that no watch uses.
	FreeMemorySet(ctx context.Context, id uint32) error
	// ClearMemorySets frees every stored region set, or none if a watch uses
	// one.
	ClearMemorySets(ctx context.Context) error
	// ReadMemorySet reads a stored region set: one data slice per region.
	ReadMemorySet(ctx context.Context, id uint32) ([][]byte, error)
	// WriteMemorySet writes a stored region set: one data slice per region,
	// each exactly the region's size.
	WriteMemorySet(ctx context.Context, id uint32, data [][]byte) error

	// SetSRAMAutoSave overrides SRAM auto-save, and reports the resulting state.
	SetSRAMAutoSave(ctx context.Context, mode sni.SRAMAutoSaveMode) (enabled, overridden bool, err error)

	// SyncSRAM writes the running game's SRAM to its save file now.
	SyncSRAM(ctx context.Context) error
}

type RemexInfo struct {
	ProtocolVersion uint32
	FirmwareVersion uint32
	// MaxWatches is how many watches can run at once.
	MaxWatches int
	// MaxWatchRegions is how many regions of up to 256 bytes all region sets
	// together can have: stored ones, and one per watch with its own Reads.
	MaxWatchRegions int
	// MaxMemorySets is how many region sets can exist at once, counting one
	// per watch with its own Reads.
	MaxMemorySets int

	SRAMAutoSaveEnabled    bool
	SRAMAutoSaveOverridden bool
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

// MemorySetWatch fires as MemoryWatch does, and reads the stored region set
// MemorySetID.
type MemorySetWatch struct {
	Counter      AddressTuple
	CounterBits  uint8
	CounterPhase uint8
	MemorySetID  uint32
}

type MemorySetWatchEvent struct {
	// Counter is the counter value that fired the watch.
	Counter uint8
	// Skipped counts fires that sent no data since the previous event.
	Skipped uint32
	// Data is the set's data, one slice per region in set order.
	Data [][]byte
}

// MemorySet is a stored region set.
type MemorySet struct {
	ID uint32
	// Regions are the set's reads as defined, with sized but unread Data.
	Regions   []MemoryReadResponse
	TotalSize int
	// Watches is how many running watches use the set.
	Watches int
}

type MemoryWatchEvent struct {
	// Counter is the counter value that fired the watch.
	Counter uint8
	// Skipped counts fires that sent no data since the previous event.
	Skipped uint32
	// Responses are the reads, in request order.
	Responses []MemoryReadResponse
}

// RemexFilesystem is implemented by devices that offer the Remex filesystem
// opcodes (sd2snes src/REMEX.md, section 10) on their SD card, or on the folder
// an emulator serves as one. Paths are absolute and UTF-8, under the rules of
// REMEX.md section 10.3; names match case-insensitively.
//
// Errors carry gRPC codes: NotFound for a missing file or folder,
// AlreadyExists, FailedPrecondition for a read-only, open or non-empty entry or
// a device that cannot serve files now, InvalidArgument for a bad path or
// argument, ResourceExhausted for a full card, Unavailable while MSU-1 is
// streaming, and Aborted when the transfer was cut short by the device's
// Remex session ending.
type RemexFilesystem interface {
	// RemexFilesystemInfo reports the device's filesystem limits and state,
	// and with freeSpace also the card's size and free space (which can take
	// several seconds the first time after the card is mounted).
	RemexFilesystemInfo(ctx context.Context, freeSpace bool) (RemexFilesystemInfo, error)

	// RemexStat describes a file or folder; "/" is the root folder.
	RemexStat(ctx context.Context, path string) (RemexDirEntry, error)

	// RemexListDirectory lists a folder, without "." and "..", in the order
	// the entries are stored, calling deliver once per batch the device sends.
	RemexListDirectory(ctx context.Context, path string, deliver func([]RemexDirEntry) error) error

	// RemexMakeDirectory creates a folder. With existOK an existing folder is
	// not an error; with parents missing parent folders are created too.
	RemexMakeDirectory(ctx context.Context, path string, existOK, parents bool) error

	// RemexRemove removes a file or an empty folder.
	RemexRemove(ctx context.Context, path string) error

	// RemexRename renames or moves a file or folder. With replace an existing
	// destination file is removed first.
	RemexRename(ctx context.Context, from, to string, replace bool) error

	// RemexSetFileInfo sets a file's or folder's time and attributes.
	RemexSetFileInfo(ctx context.Context, path string, info RemexSetFileInfo) error

	// RemexReadFile writes length bytes of a file, from offset, to w; length
	// 0 means to the end of the file. sizeReceived, if not nil, gets the
	// file's size first; progress, if not nil, gets the bytes delivered so far
	// and the number that will be.
	RemexReadFile(ctx context.Context, path string, offset, length uint32, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (n uint32, err error)

	// RemexWriteFile writes req.Size bytes from r to a file. progress, if not
	// nil, gets the bytes the device has written to the card so far.
	RemexWriteFile(ctx context.Context, req RemexWriteFileRequest, r io.Reader, progress ProgressReportFunc) (RemexWriteFileResult, error)

	// RemexTruncateFile shortens a file to size bytes.
	RemexTruncateFile(ctx context.Context, path string, size uint32) error

	// RemexFileCRC32 computes, on the device, the CRC-32 (as zlib's crc32)
	// of length bytes of a file from offset; length 0 means to the end. It
	// returns the CRC and the number of bytes it covers.
	RemexFileCRC32(ctx context.Context, path string, offset, length uint32) (crc uint32, n uint32, err error)
}

type RemexFilesystemInfo struct {
	// MaxHandles is how many files and folders the device can have open at
	// once; MaxFiles and MaxDirs limit each kind.
	MaxHandles int
	MaxFiles   int
	MaxDirs    int
	// MaxPath is the longest path, in code page 1252 characters.
	MaxPath int
	// MaxIO is the most bytes per read or write request.
	MaxIO int
	// MaxCRC is the most bytes the device checksums per request.
	MaxCRC uint32

	CardMounted bool
	// MSU1Active is set while MSU-1 streaming makes the device refuse file
	// requests (Unavailable).
	MSU1Active bool

	// with freeSpace:
	ClusterBytes  uint32
	TotalClusters uint32
	FreeClusters  uint32
}

// RemexDirEntry describes a file or folder.
type RemexDirEntry struct {
	// Name is the name as stored, or the 8.3 short name if ShortName.
	Name string
	// Size is the file size in bytes; 0 for a folder.
	Size uint32
	// FDate and FTime are the FAT date and time of the last modification,
	// local time; 0 when unknown.
	FDate uint16
	FTime uint16
	// Attr are the FAT attributes: $01 read-only, $02 hidden, $04 system,
	// $10 folder, $20 archive.
	Attr uint8
	// ShortName is set when the long name has characters the device cannot
	// represent, and Name is the 8.3 short name instead.
	ShortName bool
}

func (e RemexDirEntry) IsDir() bool { return e.Attr&0x10 != 0 }

type RemexSetFileInfo struct {
	SetTime bool
	FDate   uint16
	FTime   uint16
	// SetAttr changes the attributes AttrMask selects ($01, $02, $04, $20)
	// to their values in Attr.
	SetAttr  bool
	Attr     uint8
	AttrMask uint8
}

// RemexWriteMode says what to do about an existing or a missing file.
type RemexWriteMode uint8

const (
	// RemexWriteOpenExisting writes into an existing file.
	RemexWriteOpenExisting RemexWriteMode = 0
	// RemexWriteCreateNew creates a file that must not exist yet.
	RemexWriteCreateNew RemexWriteMode = 1
	// RemexWriteTruncate creates the file, or empties it if it exists.
	RemexWriteTruncate RemexWriteMode = 2
	// RemexWriteOpenOrCreate writes into the file, creating it if missing.
	RemexWriteOpenOrCreate RemexWriteMode = 3
)

type RemexWriteFileRequest struct {
	Path string
	Mode RemexWriteMode
	// Offset is where the data goes; it may not be past the end of the file.
	Offset uint32
	// Size is how many bytes will be written.
	Size uint32
	// Atomic writes to a temporary file in the same folder and renames it over
	// Path once complete and checked, so Path never holds a partial file. It
	// needs Mode RemexWriteCreateNew or RemexWriteTruncate and Offset 0.
	Atomic bool
	// Verify checks the written range against a CRC-32 the device computes.
	Verify bool
}

type RemexWriteFileResult struct {
	// Size is the file's size afterwards.
	Size uint32
	// CRC32 is the CRC-32 of the data written.
	CRC32 uint32
	// Verified is set when the device's CRC-32 of the written range matched.
	Verified bool
}
