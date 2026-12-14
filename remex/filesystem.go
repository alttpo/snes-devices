package remex

import (
	"context"
	"io"
	"strings"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/alttpo/snes-devices/remex/remexpath"
)

// The devices.DeviceFilesystem methods over the Remex filesystem opcodes
// (hello features bit 0). They keep the semantics of the FXPAK's legacy
// commands, so a driver can use them in place of those: PutFile creates or
// truncates, RenameFile renames within the source's folder, MakeDirectory
// fails if the folder exists. The differences: names are UTF-8 (legacy sent
// the path's bytes as code page 1252), and listings leave out "." and "..".
//
// A driver with a legacy protocol checks FSAvailable first; for one without,
// these report Unimplemented when the device has no filesystem.

// LegacyPath turns a path as legacy clients give it into a Remex path:
// absolute, with no trailing /.
func LegacyPath(p string) string {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	return p
}

func (d *Device) ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error) {
	files := make([]devices.DirEntry, 0, 10)
	err := d.RemexListDirectory(ctx, LegacyPath(path), func(entries []devices.RemexDirEntry) error {
		for _, e := range entries {
			t := sni.DirEntryType_File
			if e.IsDir() {
				t = sni.DirEntryType_Directory
			}
			files = append(files, devices.DirEntry{Name: e.Name, Type: t})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func (d *Device) MakeDirectory(ctx context.Context, path string) error {
	return d.RemexMakeDirectory(ctx, LegacyPath(path), false, false)
}

func (d *Device) RemoveFile(ctx context.Context, path string) error {
	return d.RemexRemove(ctx, LegacyPath(path))
}

func (d *Device) RenameFile(ctx context.Context, path, newFilename string) error {
	from := LegacyPath(path)
	dir, _ := remexpath.Split(from)
	return d.RemexRename(ctx, from, remexpath.Join(dir, newFilename), false)
}

func (d *Device) PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress devices.ProgressReportFunc) (n uint32, err error) {
	_, err = d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{
		Path: LegacyPath(path),
		Mode: devices.RemexWriteTruncate,
		Size: size,
	}, r, func(current, total uint32) {
		n = current
		if progress != nil {
			progress(current, total)
		}
	})
	return n, err
}

func (d *Device) GetFile(ctx context.Context, path string, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (size uint32, err error) {
	return d.RemexReadFile(ctx, LegacyPath(path), 0, 0, w, sizeReceived, progress)
}
