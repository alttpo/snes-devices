package devices

import (
	"context"
	"errors"
	"fmt"
	"github.com/alttpo/snes-devices/config"
	"github.com/alttpo/snes-devices/protos/sni"
	"io"
	"log"
	"net/url"

	"google.golang.org/grpc/codes"
)

// AutoCloseableDevice is a Device wrapper that ensures that a valid Device instance is always used for every
// interface method call. On severe errors the Device is closed and reopened when needed again.
type AutoCloseableDevice interface {
	io.Closer
	DeviceControl
	DeviceMemory
	DeviceFilesystem
	DeviceInfo
	DeviceNWA
	DeviceRemex
	RemexFilesystem

	URI() *url.URL
	DeviceKey() string
}

type autoCloseableDevice struct {
	container DeviceContainer
	uri       *url.URL
	deviceKey string

	logger *log.Logger
}

// var (
// 	sniDebug       bool
// 	sniDebugParsed bool
// )

func NewAutoCloseableDevice(container DeviceContainer, uri *url.URL, deviceKey string) AutoCloseableDevice {
	if container == nil {
		panic(fmt.Errorf("container cannot be nil"))
	}
	if uri == nil {
		panic(fmt.Errorf("uri cannot be nil"))
	}

	var logger *log.Logger
	if config.Get().GetBool("debug") {
		defaultLogger := log.Default()
		logger = log.New(
			defaultLogger.Writer(),
			fmt.Sprintf("autoCloseable[%s:%s]: ", uri.Scheme, deviceKey),
			defaultLogger.Flags()|log.Lmsgprefix,
		)
	}

	return &autoCloseableDevice{
		container: container,
		uri:       uri,
		deviceKey: deviceKey,
		logger:    logger,
	}
}

type deviceUser func(ctx context.Context, device Device) error

func (a *autoCloseableDevice) ensureOpened(ctx context.Context, use deviceUser) (err error) {
	b := a.container
	deviceKey := a.deviceKey

	var device Device
	device, err = b.GetOrOpenDevice(deviceKey, a.uri)
	if err != nil {
		return
	}

	err = use(ctx, device)

	// Check for fatal error and close device if so:
	var derr DeviceError
	if errors.As(err, &derr) && derr.IsFatal() {
		oerr := device.Close()
		if oerr != nil {
			log.Printf("autoCloseableDevice.ensureOpened(): device.Close(): %v\n", oerr)
		}
		b.DeleteDevice(a.deviceKey)
		return
	}

	if device.IsClosed() {
		b.DeleteDevice(a.deviceKey)
	}
	return
}

func (a *autoCloseableDevice) URI() *url.URL {
	return a.uri
}

func (a *autoCloseableDevice) DeviceKey() string {
	return a.deviceKey
}

func (a *autoCloseableDevice) Close() error {
	d, ok := a.container.GetDevice(a.deviceKey)
	if !ok {
		return nil
	}
	if a.logger != nil {
		a.logger.Printf("Close() {\n")
	}
	err := d.Close()
	if a.logger != nil {
		a.logger.Printf("Close() } -> (%#v)\n", err)
	}
	a.container.DeleteDevice(a.deviceKey)
	return err
}

func (a *autoCloseableDevice) ResetSystem(ctx context.Context) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("ResetSystem() {\n")
		}
		err = device.ResetSystem(ctx)
		if a.logger != nil {
			a.logger.Printf("ResetSystem() } -> (%#v)\n", err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) ResetToMenu(ctx context.Context) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("ResetToMenu() {\n")
		}
		err = device.ResetToMenu(ctx)
		if a.logger != nil {
			a.logger.Printf("ResetToMenu() } -> (%#v)\n", err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) PauseUnpause(ctx context.Context, pausedState bool) (ok bool, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("PauseUnpause(%#v) {\n", pausedState)
		}
		ok, err = device.PauseUnpause(ctx, pausedState)
		if a.logger != nil {
			a.logger.Printf("PauseUnpause(%#v) } -> (%#v, %#v)\n", pausedState, ok, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) PauseToggle(ctx context.Context) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("PauseToggle() {\n")
		}
		err = device.PauseToggle(ctx)
		if a.logger != nil {
			a.logger.Printf("PauseToggle() } -> (%#v)\n", err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (rsp bool, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("RequiresMemoryMappingForAddressSpace(%#v) {\n", addressSpace)
		}
		rsp, err = device.RequiresMemoryMappingForAddressSpace(ctx, addressSpace)
		if a.logger != nil {
			a.logger.Printf("RequiresMemoryMappingForAddressSpace(%#v) } -> (%#v, %#v)\n", addressSpace, rsp, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) RequiresMemoryMappingForAddress(ctx context.Context, address AddressTuple) (rsp bool, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("RequiresMemoryMappingForAddress(%#v) {\n", address)
		}
		rsp, err = device.RequiresMemoryMappingForAddress(ctx, address)
		if a.logger != nil {
			a.logger.Printf("RequiresMemoryMappingForAddress(%#v) } -> (%#v, %#v)\n", address, rsp, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) MultiReadMemory(ctx context.Context, reads ...MemoryReadRequest) (rsp []MemoryReadResponse, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("MultiReadMemory(%#v) {\n", reads)
		}
		rsp, err = device.MultiReadMemory(ctx, reads...)
		if a.logger != nil {
			a.logger.Printf("MultiReadMemory(%#v) } -> (%#v, %#v)\n", reads, rsp, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) MultiWriteMemory(ctx context.Context, writes ...MemoryWriteRequest) (rsp []MemoryWriteResponse, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		if a.logger != nil {
			a.logger.Printf("MultiWriteMemory(%#v) {\n", writes)
		}
		rsp, err = device.MultiWriteMemory(ctx, writes...)
		if a.logger != nil {
			a.logger.Printf("MultiWriteMemory(%#v) } -> (%#v, %#v)\n", writes, rsp, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		inf, ok := device.(DeviceInfo)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceInfo not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("FetchFields(%#v) {\n", fields)
		}
		values, err = inf.FetchFields(ctx, fields...)
		if a.logger != nil {
			a.logger.Printf("FetchFields(%#v) } -> (%#v, %#v)\n", fields, values, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) ReadDirectory(ctx context.Context, path string) (rsp []DirEntry, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("ReadDirectory(%#v) {\n", path)
		}
		rsp, err = fs.ReadDirectory(ctx, path)
		if a.logger != nil {
			a.logger.Printf("ReadDirectory(%#v) } -> (%#v, %#v)\n", path, rsp, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) MakeDirectory(ctx context.Context, path string) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("MakeDirectory(%#v) {\n", path)
		}
		err = fs.MakeDirectory(ctx, path)
		if a.logger != nil {
			a.logger.Printf("MakeDirectory(%#v) } -> (%#v)\n", path, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) RemoveFile(ctx context.Context, path string) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("RemoveFile(%#v) {\n", path)
		}
		err = fs.RemoveFile(ctx, path)
		if a.logger != nil {
			a.logger.Printf("RemoveFile(%#v) } -> (%#v)\n", path, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) RenameFile(ctx context.Context, path, newFilename string) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("RenameFile(%#v, %#v) {\n", path, newFilename)
		}
		err = fs.RenameFile(ctx, path, newFilename)
		if a.logger != nil {
			a.logger.Printf("RenameFile(%#v, %#v) } -> (%#v)\n", path, newFilename, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress ProgressReportFunc) (n uint32, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("PutFile(%#v, %#v) {\n", path, size)
		}
		n, err = fs.PutFile(ctx, path, size, r, progress)
		if a.logger != nil {
			a.logger.Printf("PutFile(%#v, %#v) } -> (%#v, %#v)\n", path, size, n, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) GetFile(ctx context.Context, path string, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (size uint32, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("GetFile(%#v) {\n", path)
		}
		size, err = fs.GetFile(ctx, path, w, sizeReceived, progress)
		if a.logger != nil {
			a.logger.Printf("GetFile(%#v) } -> (%#v, %#v)\n", path, size, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) BootFile(ctx context.Context, path string) (err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		fs, ok := device.(DeviceFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("BootFile(%#v) {\n", path)
		}
		err = fs.BootFile(ctx, path)
		if a.logger != nil {
			a.logger.Printf("BootFile(%#v) } -> (%#v)\n", path, err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) NWACommand(ctx context.Context, cmd string, args string, binaryArg []byte) (asciiReply []map[string]string, binaryReply []byte, err error) {
	err = a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		nwa, ok := device.(DeviceNWA)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceNWA not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("NWACommand(%#v, %#v, binary=%#v (%d bytes)) {\n", cmd, args, binaryArg != nil, len(binaryArg))
		}
		asciiReply, binaryArg, err = nwa.NWACommand(ctx, cmd, args, binaryArg)
		if a.logger != nil {
			a.logger.Printf("NWACommand(%#v, %#v, binary=%#v (%d bytes)) } -> (%#v, binary=%#v (%d bytes), %#v)\n",
				cmd, args, binaryArg != nil, len(binaryArg),
				asciiReply, binaryReply != nil, len(binaryReply),
				err)
		}
		return
	})
	return
}

func (a *autoCloseableDevice) remex(ctx context.Context, f func(r DeviceRemex) error) error {
	return a.ensureOpened(ctx, func(ctx context.Context, device Device) error {
		r, ok := device.(DeviceRemex)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("DeviceRemex not implemented"))
		}
		return f(r)
	})
}

func (a *autoCloseableDevice) RemexInfo(ctx context.Context) (info RemexInfo, err error) {
	err = a.remex(ctx, func(r DeviceRemex) (err error) {
		info, err = r.RemexInfo(ctx)
		return
	})
	return
}

func (a *autoCloseableDevice) WatchMemory(ctx context.Context, watch MemoryWatch, deliver func(MemoryWatchEvent) error) error {
	return a.remex(ctx, func(r DeviceRemex) error {
		if a.logger != nil {
			a.logger.Printf("WatchMemory(%#v) {\n", watch)
		}
		err := r.WatchMemory(ctx, watch, deliver)
		if a.logger != nil {
			a.logger.Printf("WatchMemory(%#v) } -> (%#v)\n", watch, err)
		}
		return err
	})
}

func (a *autoCloseableDevice) SetSRAMAutoSave(ctx context.Context, mode sni.SRAMAutoSaveMode) (enabled, overridden bool, err error) {
	err = a.remex(ctx, func(r DeviceRemex) (err error) {
		enabled, overridden, err = r.SetSRAMAutoSave(ctx, mode)
		return
	})
	return
}

func (a *autoCloseableDevice) SyncSRAM(ctx context.Context) error {
	return a.remex(ctx, func(r DeviceRemex) error { return r.SyncSRAM(ctx) })
}

func (a *autoCloseableDevice) WatchMemorySet(ctx context.Context, watch MemorySetWatch, deliver func(MemorySetWatchEvent) error) error {
	return a.remex(ctx, func(r DeviceRemex) error {
		if a.logger != nil {
			a.logger.Printf("WatchMemorySet(%#v) {\n", watch)
		}
		err := r.WatchMemorySet(ctx, watch, deliver)
		if a.logger != nil {
			a.logger.Printf("WatchMemorySet(%#v) } -> (%#v)\n", watch, err)
		}
		return err
	})
}

func (a *autoCloseableDevice) ClearWatches(ctx context.Context) error {
	return a.remex(ctx, func(r DeviceRemex) error { return r.ClearWatches(ctx) })
}

func (a *autoCloseableDevice) DefineMemorySet(ctx context.Context, regions []MemoryReadRequest) (set MemorySet, err error) {
	err = a.remex(ctx, func(r DeviceRemex) (err error) {
		set, err = r.DefineMemorySet(ctx, regions)
		return
	})
	return
}

func (a *autoCloseableDevice) ListMemorySets(ctx context.Context) (sets []MemorySet, err error) {
	err = a.remex(ctx, func(r DeviceRemex) (err error) {
		sets, err = r.ListMemorySets(ctx)
		return
	})
	return
}

func (a *autoCloseableDevice) FreeMemorySet(ctx context.Context, id uint32) error {
	return a.remex(ctx, func(r DeviceRemex) error { return r.FreeMemorySet(ctx, id) })
}

func (a *autoCloseableDevice) ClearMemorySets(ctx context.Context) error {
	return a.remex(ctx, func(r DeviceRemex) error { return r.ClearMemorySets(ctx) })
}

func (a *autoCloseableDevice) ReadMemorySet(ctx context.Context, id uint32) (rsp [][]byte, err error) {
	err = a.remex(ctx, func(r DeviceRemex) (err error) {
		rsp, err = r.ReadMemorySet(ctx, id)
		return
	})
	return
}

func (a *autoCloseableDevice) WriteMemorySet(ctx context.Context, id uint32, data [][]byte) error {
	return a.remex(ctx, func(r DeviceRemex) error { return r.WriteMemorySet(ctx, id, data) })
}

func (a *autoCloseableDevice) remexFS(ctx context.Context, name string, args any, f func(r RemexFilesystem) error) error {
	return a.ensureOpened(ctx, func(ctx context.Context, device Device) (err error) {
		r, ok := device.(RemexFilesystem)
		if !ok {
			return WithCode(codes.Unimplemented, fmt.Errorf("RemexFilesystem not implemented"))
		}
		if a.logger != nil {
			a.logger.Printf("%s(%#v) {\n", name, args)
		}
		err = f(r)
		if a.logger != nil {
			a.logger.Printf("%s(%#v) } -> (%#v)\n", name, args, err)
		}
		return
	})
}

func (a *autoCloseableDevice) RemexFilesystemInfo(ctx context.Context, freeSpace bool) (info RemexFilesystemInfo, err error) {
	err = a.remexFS(ctx, "RemexFilesystemInfo", freeSpace, func(r RemexFilesystem) (err error) {
		info, err = r.RemexFilesystemInfo(ctx, freeSpace)
		return
	})
	return
}

func (a *autoCloseableDevice) RemexStat(ctx context.Context, path string) (e RemexDirEntry, err error) {
	err = a.remexFS(ctx, "RemexStat", path, func(r RemexFilesystem) (err error) {
		e, err = r.RemexStat(ctx, path)
		return
	})
	return
}

func (a *autoCloseableDevice) RemexListDirectory(ctx context.Context, path string, deliver func([]RemexDirEntry) error) error {
	return a.remexFS(ctx, "RemexListDirectory", path, func(r RemexFilesystem) error {
		return r.RemexListDirectory(ctx, path, deliver)
	})
}

func (a *autoCloseableDevice) RemexMakeDirectory(ctx context.Context, path string, existOK, parents bool) error {
	return a.remexFS(ctx, "RemexMakeDirectory", path, func(r RemexFilesystem) error {
		return r.RemexMakeDirectory(ctx, path, existOK, parents)
	})
}

func (a *autoCloseableDevice) RemexRemove(ctx context.Context, path string) error {
	return a.remexFS(ctx, "RemexRemove", path, func(r RemexFilesystem) error {
		return r.RemexRemove(ctx, path)
	})
}

func (a *autoCloseableDevice) RemexRename(ctx context.Context, from, to string, replace bool) error {
	return a.remexFS(ctx, "RemexRename", []string{from, to}, func(r RemexFilesystem) error {
		return r.RemexRename(ctx, from, to, replace)
	})
}

func (a *autoCloseableDevice) RemexSetFileInfo(ctx context.Context, path string, info RemexSetFileInfo) error {
	return a.remexFS(ctx, "RemexSetFileInfo", path, func(r RemexFilesystem) error {
		return r.RemexSetFileInfo(ctx, path, info)
	})
}

func (a *autoCloseableDevice) RemexReadFile(ctx context.Context, path string, offset, length uint32, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (n uint32, err error) {
	err = a.remexFS(ctx, "RemexReadFile", path, func(r RemexFilesystem) (err error) {
		n, err = r.RemexReadFile(ctx, path, offset, length, w, sizeReceived, progress)
		return
	})
	return
}

func (a *autoCloseableDevice) RemexWriteFile(ctx context.Context, req RemexWriteFileRequest, rd io.Reader, progress ProgressReportFunc) (res RemexWriteFileResult, err error) {
	err = a.remexFS(ctx, "RemexWriteFile", req, func(r RemexFilesystem) (err error) {
		res, err = r.RemexWriteFile(ctx, req, rd, progress)
		return
	})
	return
}

func (a *autoCloseableDevice) RemexTruncateFile(ctx context.Context, path string, size uint32) error {
	return a.remexFS(ctx, "RemexTruncateFile", path, func(r RemexFilesystem) error {
		return r.RemexTruncateFile(ctx, path, size)
	})
}

func (a *autoCloseableDevice) RemexFileCRC32(ctx context.Context, path string, offset, length uint32) (crc uint32, n uint32, err error) {
	err = a.remexFS(ctx, "RemexFileCRC32", path, func(r RemexFilesystem) (err error) {
		crc, n, err = r.RemexFileCRC32(ctx, path, offset, length)
		return
	})
	return
}
