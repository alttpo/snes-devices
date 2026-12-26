package fxpaklink

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/gobwas/ws/wsutil"
)

func (d *Device) ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error) {
	if path == "" {
		path = "/"
	}

	var results []string
	err := d.do(ctx, "list "+path, true, func(c *client) (err error) {
		results, err = c.call("List", path)
		return
	})
	if err != nil {
		return nil, err
	}

	// the reply is a flat list of (type, name) pairs, with type 0 for a directory and 1 for a file:
	if len(results)%2 != 0 {
		return nil, fmt.Errorf("%s: list: malformed reply", driverName)
	}
	entries := make([]devices.DirEntry, 0, len(results)/2)
	for i := 0; i < len(results); i += 2 {
		entryType := sni.DirEntryType_File
		if results[i] == "0" {
			entryType = sni.DirEntryType_Directory
		}
		entries = append(entries, devices.DirEntry{Name: results[i+1], Type: entryType})
	}
	return entries, nil
}

// MakeDirectory creates a folder. The Link reports a refused MakeDir by closing the connection, and everything else
// that shares that connection (SNI keeps one for all its clients) loses it too. Asking for a folder that already
// exists is common (send_file asks for /.sni every time), so look first and answer here.
func (d *Device) MakeDirectory(ctx context.Context, path string) error {
	trimmed := strings.TrimRight(path, "/")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 && i+1 < len(trimmed) {
		parent, name := trimmed[:i], trimmed[i+1:]
		if parent == "" {
			parent = "/"
		}
		entries, err := d.ReadDirectory(ctx, parent)
		if err != nil {
			return err
		}
		for _, e := range entries {
			// the card is FAT: names are not case sensitive.
			if strings.EqualFold(e.Name, name) {
				return devices.DeviceNonFatal(fmt.Sprintf("%s: %q already exists", driverName, path), nil)
			}
		}
	}
	return d.command(ctx, "MakeDir", path)
}

// namesIn lists the names in the folder that holds path, and says which of them is path itself.
// found is false when the folder does not hold it. ok is false when the path has no folder part to look in.
func (d *Device) namesIn(ctx context.Context, path string) (entries []devices.DirEntry, name string, ok bool, err error) {
	trimmed := strings.TrimRight(path, "/")
	i := strings.LastIndex(trimmed, "/")
	if i < 0 || i+1 >= len(trimmed) {
		return nil, "", false, nil
	}
	parent, name := trimmed[:i], trimmed[i+1:]
	if parent == "" {
		parent = "/"
	}
	entries, err = d.ReadDirectory(ctx, parent)
	return entries, name, err == nil, err
}

func hasName(entries []devices.DirEntry, name string) bool {
	for _, e := range entries {
		// the card is FAT: names are not case sensitive.
		if strings.EqualFold(e.Name, name) {
			return true
		}
	}
	return false
}

// RemoveFile removes a file or an empty folder. The Link closes the connection, without a reason, when asked to
// remove what is not there, and everything else that shares that connection loses it too: look first.
func (d *Device) RemoveFile(ctx context.Context, path string) error {
	entries, name, ok, err := d.namesIn(ctx, path)
	if err != nil {
		return err
	}
	if ok && !hasName(entries, name) {
		return devices.DeviceNonFatal(fmt.Sprintf("%s: %q does not exist on the card", driverName, path), nil)
	}
	return d.command(ctx, "Remove", path)
}

// RenameFile renames within a folder. The Link refuses a new name that is in another folder, which file
// managers ask for when something is dragged onto a folder.
func (d *Device) RenameFile(ctx context.Context, path, newFilename string) error {
	if strings.ContainsAny(newFilename, `/\`) {
		// answered here, because the Link's own reason can be lost when it closes the connection.
		return devices.DeviceNonFatal(fmt.Sprintf(
			"%s: the Wi-Fi link cannot move %q to another folder; copy it to the computer and send it to that folder instead",
			driverName, path), nil)
	}

	// the Link closes the connection, without a reason, for a file that is not there and for a name that is taken:
	entries, name, ok, err := d.namesIn(ctx, path)
	if err != nil {
		return err
	}
	if ok {
		if !hasName(entries, name) {
			return devices.DeviceNonFatal(fmt.Sprintf("%s: %q does not exist on the card", driverName, path), nil)
		}
		// only a change of capitals leaves the name the same file's own:
		if !strings.EqualFold(name, newFilename) && hasName(entries, newFilename) {
			return devices.DeviceNonFatal(fmt.Sprintf("%s: %q already exists in that folder", driverName, newFilename), nil)
		}
	}
	return d.command(ctx, "Rename", path, newFilename)
}

func (d *Device) BootFile(ctx context.Context, path string) error {
	return d.command(ctx, "Boot", path)
}

func (d *Device) PutFile(
	ctx context.Context,
	path string,
	size uint32,
	r io.Reader,
	progress devices.ProgressReportFunc,
) (n uint32, err error) {
	err = d.do(ctx, "put file "+path, false, func(c *client) error {
		if err := c.send("PutFile", spaceSNES, path, hexOperand(size)); err != nil {
			return err
		}
		if err := c.awaitRefusal(); err != nil {
			return err
		}
		if progress != nil {
			progress(0, size)
		}

		sum := crc32.NewIEEE()
		chunks, stopReading := readSource(r, size)
		defer stopReading()
		timer := time.NewTimer(ioTimeout)
		defer timer.Stop()
		for n < size {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(ioTimeout)

			// the source belongs to an application, which may stop giving data: that must not hold the Link,
			// nor whoever wants to close the device, for ever.
			var chunk sourceChunk
			select {
			case chunk = <-chunks:
			case <-ctx.Done():
				return ctx.Err()
			case <-d.closing:
				return errDeviceClosed
			case <-timer.C:
				return fmt.Errorf("the source gave no data for %v after %d of %d bytes", ioTimeout, n, size)
			}
			if chunk.err != nil {
				return fmt.Errorf("reading the source after %d of %d bytes: %w", n, size, chunk.err)
			}
			_, _ = sum.Write(chunk.data)
			if err := c.sendBinary(chunk.data); err != nil {
				return err
			}
			n += uint32(len(chunk.data))
			if progress != nil {
				progress(n, size)
			}
		}

		if err := c.sync(); err != nil {
			return err
		}
		if !verifyFiles {
			return nil
		}
		err := c.verifyFile(path, size, sum.Sum32())
		var damaged *damagedFileError
		if err != nil && !errors.As(err, &damaged) {
			err = &uncheckedFileError{err}
		}
		return err
	})
	if err != nil {
		var unchecked *uncheckedFileError
		if errors.As(err, &unchecked) {
			notifyUncheckedFile(path, err)
		} else {
			notifyRefusedFile(path, err)
			notifyDamagedFile(path, err)
			// the application giving up by itself is not news to it:
			var closed wsutil.ClosedError
			var damaged *damagedFileError
			if ctx.Err() == nil && !errors.As(err, &damaged) && !(errors.As(err, &closed) && closed.Reason != "") {
				notifyInterruptedFile(path)
			}
		}
	}
	return n, err
}

// putChunkSize is the size of the binary frames that carry a file to the Link.
var putChunkSize = sendChunkSize

var errDeviceClosed = errors.New("the device was closed")

// sourceChunk is a piece of a file, as read from the application that sends it.
type sourceChunk struct {
	data []byte
	err  error
}

// readSource reads size bytes of r in pieces, ahead of their use, so that a source that stops giving data can be
// given up on. The reading goes on in the background until r answers; stop ends it afterwards. Each piece has
// its own buffer, since one given up on may still be filled later.
func readSource(r io.Reader, size uint32) (chunks <-chan sourceChunk, stop func()) {
	out := make(chan sourceChunk, 8)
	quit := make(chan struct{})
	go func() {
		for left := size; left > 0; {
			buf := make([]byte, min(uint32(putChunkSize), left))
			_, err := io.ReadFull(r, buf)
			select {
			case out <- sourceChunk{buf, err}:
			case <-quit:
				return
			}
			if err != nil {
				return
			}
			left -= uint32(len(buf))
		}
	}()
	return out, func() { close(quit) }
}

// writeWithin hands data to the application that receives a file, which may stop taking it.
func (d *Device) writeWithin(ctx context.Context, w io.Writer, p []byte) error {
	return d.within(ctx, func() error {
		_, err := w.Write(p)
		return err
	})
}

// within runs f, which belongs to an application and may never return, and gives up on it after ioTimeout, when
// ctx ends or when the device is closed. f goes on in the background in that case.
func (d *Device) within(ctx context.Context, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	timer := time.NewTimer(ioTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-d.closing:
		return errDeviceClosed
	case <-timer.C:
		return fmt.Errorf("the application took no data for %v", ioTimeout)
	}
}

// verifyFiles is whether a file sent to the card is read back and compared with what was sent.
var verifyFiles = true

// damagedFileError says that a file read back from the card is not the one that was sent.
type damagedFileError struct {
	size, gotSize uint32
	sum, gotSum   uint32
}

func (e *damagedFileError) Error() string {
	if e.gotSize != e.size {
		return fmt.Sprintf("the file on the card has %d bytes instead of %d; send it again", e.gotSize, e.size)
	}
	return fmt.Sprintf("the file on the card differs from the one sent (CRC32 %08x instead of %08x); send it again",
		e.gotSum, e.sum)
}

// uncheckedFileError says that a file was sent, but could not be read back to be checked.
type uncheckedFileError struct{ err error }

func (e *uncheckedFileError) Error() string {
	return "the file was sent, but could not be checked: " + e.err.Error()
}

func (e *uncheckedFileError) Unwrap() error { return e.err }

// verifyFile reads a file back from the card and compares it with what was sent. The Link writes it to the card
// through the cartridge's USB port, after the Wi-Fi; a file that reached the card short or changed would
// otherwise show only when the game crashes or fails to start.
func (c *client) verifyFile(path string, size uint32, sum uint32) error {
	results, err := c.call("GetFile", path)
	if err != nil {
		return err
	}
	gotSize, err := parseFileSize(results)
	if err != nil {
		return err
	}
	got := crc32.NewIEEE()
	// read all of it even when the size is wrong: the Link sends it all, and the connection stays usable.
	if err := c.readBinary(int(gotSize), ioTimeout, func(p []byte) error {
		_, _ = got.Write(p)
		return nil
	}); err != nil {
		return err
	}
	if gotSize != size || got.Sum32() != sum {
		return &damagedFileError{size: size, gotSize: gotSize, sum: sum, gotSum: got.Sum32()}
	}
	return nil
}

func parseFileSize(results []string) (uint32, error) {
	if len(results) < 1 {
		return 0, errors.New("no file size in the reply")
	}
	size, err := strconv.ParseUint(results[0], 16, 32)
	if err != nil {
		return 0, fmt.Errorf("bad file size %q: %w", results[0], err)
	}
	return uint32(size), nil
}

func (d *Device) GetFile(
	ctx context.Context,
	path string,
	w io.Writer,
	sizeReceived devices.SizeReceivedFunc,
	progress devices.ProgressReportFunc,
) (size uint32, err error) {
	// not repeatable: data may already have been written to w.
	err = d.do(ctx, "get file "+path, false, func(c *client) error {
		results, err := c.call("GetFile", path)
		if err != nil {
			return err
		}
		if size, err = parseFileSize(results); err != nil {
			return err
		}

		if sizeReceived != nil {
			if err := d.within(ctx, func() error { sizeReceived(size); return nil }); err != nil {
				return err
			}
		}
		if progress != nil {
			progress(0, size)
		}

		received := uint32(0)
		return c.readBinary(int(size), ioTimeout, func(p []byte) error {
			if err := d.writeWithin(ctx, w, p); err != nil {
				return err
			}
			received += uint32(len(p))
			if progress != nil {
				progress(received, size)
			}
			return nil
		})
	})
	return size, err
}
