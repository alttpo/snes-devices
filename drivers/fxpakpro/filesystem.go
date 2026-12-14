package fxpakpro

import (
	"context"
	"io"

	"github.com/alttpo/snes-devices/devices"
)

// The DeviceFilesystem methods use the Remex filesystem opcodes whenever the
// device offers them (hello features bit 0), so they no longer end the Remex
// session, and fall back to the legacy commands otherwise. Over Remex they keep
// the legacy semantics; see remex.Device.ReadDirectory and the rest.

func (d *Device) ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error) {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return nil, err
	} else if !ok {
		return d.listFiles(ctx, path)
	}
	return d.Device.ReadDirectory(ctx, path)
}

func (d *Device) MakeDirectory(ctx context.Context, path string) error {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return err
	} else if !ok {
		return d.mkdir(ctx, path)
	}
	return d.Device.MakeDirectory(ctx, path)
}

func (d *Device) RemoveFile(ctx context.Context, path string) error {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return err
	} else if !ok {
		return d.rm(ctx, path)
	}
	return d.Device.RemoveFile(ctx, path)
}

func (d *Device) RenameFile(ctx context.Context, path, newFilename string) error {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return err
	} else if !ok {
		return d.mv(ctx, path, newFilename)
	}
	return d.Device.RenameFile(ctx, path, newFilename)
}

func (d *Device) PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress devices.ProgressReportFunc) (n uint32, err error) {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return 0, err
	} else if !ok {
		return d.putFile(ctx, path, size, r, progress)
	}
	return d.Device.PutFile(ctx, path, size, r, progress)
}

func (d *Device) GetFile(ctx context.Context, path string, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (size uint32, err error) {
	if ok, err := d.Device.FSAvailable(ctx); err != nil {
		return 0, err
	} else if !ok {
		return d.getFile(ctx, path, w, sizeReceived, progress)
	}
	return d.Device.GetFile(ctx, path, w, sizeReceived, progress)
}
