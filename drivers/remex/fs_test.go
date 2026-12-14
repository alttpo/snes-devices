package remex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/alttpo/snes-devices/remex/remexsim"
	"google.golang.org/grpc/codes"
)

// Tests of the Remex filesystem client against remexsim's in-memory card.

// newSimDeviceAt opens another device on sim, so that it reads a new hello.
func newSimDeviceAt(t *testing.T, sim *remexsim.Device) (*remexsim.Device, *Device) {
	t.Helper()
	dev, err := testDriver.openDevice(&url.URL{Scheme: driverName, Host: sim.Addr()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	d := dev.(*Device)
	t.Cleanup(func() { _ = d.Close() })
	return sim, d
}

func testData(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func TestRemexFS_helloAndCapabilities(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	if ok, err := d.FSAvailable(ctx); err != nil || !ok {
		t.Fatalf("FSAvailable = %v, %v", ok, err)
	}
	if !probe(sim.Addr()) {
		t.Fatalf("probe failed")
	}
	if f, _ := features.Load(sim.Addr()); f != uint32(remexsim.FeatureFilesystem|remexsim.FeatureInfo|remexsim.FeatureReset|remexsim.FeatureBoot) {
		t.Fatalf("features = %v", f)
	}

	info, err := d.RemexFilesystemInfo(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if info.MaxHandles != 8 || info.MaxFiles != 2 || info.MaxDirs != 2 || info.MaxPath != 255 ||
		info.MaxIO != 4096 || info.MaxCRC != 65536 || !info.CardMounted || info.MSU1Active {
		t.Errorf("info = %+v", info)
	}
	if info.ClusterBytes != remexsim.ClusterSize || info.FreeClusters != info.TotalClusters || info.TotalClusters == 0 {
		t.Errorf("free space = %+v", info)
	}

	// a device without the filesystem
	sim3, err := remexsim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sim3.Close()
	sim3.SetFilesystem(false)
	probe(sim3.Addr())
	if f, _ := features.Load(sim3.Addr()); f != uint32(remexsim.FeatureInfo|remexsim.FeatureReset) {
		t.Fatalf("features without a filesystem = %v", f)
	}
}

func TestRemexFS_unavailable(t *testing.T) {
	sim, d := newSimDevice(t)
	sim.SetFilesystem(false)
	ctx := context.Background()
	// the session's hello was read before the change: start a new one
	_ = d.Close()
	_, d = newSimDeviceAt(t, sim)

	_, err := d.RemexStat(ctx, "/")
	wantCode(t, "RemexStat", err, codes.Unimplemented)
	// DeviceFilesystem falls back to legacy, which a TCP device does not speak
	_, err = d.ReadDirectory(ctx, "/")
	wantCode(t, "ReadDirectory", err, codes.Unimplemented)
}

func TestRemexFS_deviceFilesystem(t *testing.T) {
	sim, d := newSimDevice(t)
	conns := sim.Stats().Connections
	ctx := context.Background()

	if err := d.MakeDirectory(ctx, "roms/"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}
	err := d.MakeDirectory(ctx, "/roms")
	wantCode(t, "MakeDirectory of an existing folder", err, codes.AlreadyExists)

	data := testData(100_000, 1)
	var last uint32
	n, err := d.PutFile(ctx, "/roms/Zelda.sfc", uint32(len(data)), bytes.NewReader(data), func(cur, total uint32) {
		if cur < last || total != uint32(len(data)) {
			t.Errorf("progress %d/%d after %d", cur, total, last)
		}
		last = cur
	})
	if err != nil || n != uint32(len(data)) || last != n {
		t.Fatalf("PutFile = %d, %v (progress %d)", n, err, last)
	}
	if got, _ := sim.ReadFile("/roms/Zelda.sfc"); !bytes.Equal(got, data) {
		t.Fatalf("card holds %d bytes", len(got))
	}
	// PutFile truncates
	if _, err = d.PutFile(ctx, "/roms/zelda.SFC", 3, strings.NewReader("abc"), nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := sim.ReadFile("/roms/Zelda.sfc"); string(got) != "abc" {
		t.Fatalf("after truncating PutFile: %q", got)
	}
	if _, err = d.PutFile(ctx, "/roms/Zelda.sfc", uint32(len(data)), bytes.NewReader(data), nil); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	var gotSize uint32
	size, err := d.GetFile(ctx, "roms/ZELDA.sfc", &buf, func(s uint32) { gotSize = s }, nil)
	if err != nil || size != uint32(len(data)) || gotSize != size || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("GetFile = %d, %v (size %d, %d bytes)", size, err, gotSize, buf.Len())
	}

	if err = d.RenameFile(ctx, "/roms/Zelda.sfc", "Link.sfc"); err != nil {
		t.Fatalf("RenameFile: %v", err)
	}
	if err = sim.MkdirAll("/roms/sub"); err != nil {
		t.Fatal(err)
	}
	entries, err := d.ReadDirectory(ctx, "/roms")
	if err != nil {
		t.Fatal(err)
	}
	want := []devices.DirEntry{{Name: "Link.sfc", Type: sni.DirEntryType_File}, {Name: "sub", Type: sni.DirEntryType_Directory}}
	if fmt.Sprint(entries) != fmt.Sprint(want) {
		t.Fatalf("ReadDirectory = %v", entries)
	}

	err = d.RemoveFile(ctx, "/roms")
	wantCode(t, "RemoveFile of a non-empty folder", err, codes.FailedPrecondition)
	err = d.RemoveFile(ctx, "/roms/Zelda.sfc")
	wantCode(t, "RemoveFile of a missing file", err, codes.NotFound)
	if err = d.RemoveFile(ctx, "/roms/link.sfc"); err != nil {
		t.Fatal(err)
	}
	if sim.Exists("/roms/Link.sfc") {
		t.Fatalf("file not removed")
	}
	if s := sim.Stats(); s.Connections != conns {
		t.Errorf("%d connections, from %d; the session should have lasted", s.Connections, conns)
	}
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
}

func TestRemexFS_readRanges(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	data := testData(50_000, 2)
	if err := sim.WriteFile("/f.bin", data); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ off, length, want uint32 }{
		{0, 0, 50_000},
		{0, 1, 1},
		{4095, 2, 2},
		{10_000, 0, 40_000},
		{10_000, 20_000, 20_000},
		{49_999, 100, 1},
		{50_000, 0, 0},
		{60_000, 10, 0},
	} {
		var buf bytes.Buffer
		var size, lastCur, lastTotal uint32
		n, err := d.RemexReadFile(ctx, "/F.BIN", c.off, c.length, &buf, func(s uint32) { size = s }, func(cur, total uint32) {
			lastCur, lastTotal = cur, total
		})
		if err != nil || n != c.want || size != 50_000 || lastCur != n || lastTotal != c.want {
			t.Fatalf("read %d+%d = %d, %v (size %d, progress %d/%d)", c.off, c.length, n, err, size, lastCur, lastTotal)
		}
		end := min(int(c.off)+int(c.want), len(data))
		if c.want > 0 && !bytes.Equal(buf.Bytes(), data[c.off:end]) {
			t.Fatalf("read %d+%d: wrong data", c.off, c.length)
		}
	}
	_, err := d.RemexReadFile(ctx, "/missing", 0, 0, io.Discard, nil, nil)
	wantCode(t, "read of a missing file", err, codes.NotFound)
	_, err = d.RemexReadFile(ctx, "/no/such/file", 0, 0, io.Discard, nil, nil)
	wantCode(t, "read in a missing folder", err, codes.NotFound)
	_, err = d.RemexReadFile(ctx, "relative", 0, 0, io.Discard, nil, nil)
	wantCode(t, "read of a bad path", err, codes.InvalidArgument)
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
}

func TestRemexFS_writeModes(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	w := func(req devices.RemexWriteFileRequest, data string) (devices.RemexWriteFileResult, error) {
		req.Size = uint32(len(data))
		return d.RemexWriteFile(ctx, req, strings.NewReader(data), nil)
	}
	check := func(want string) {
		t.Helper()
		if got, err := sim.ReadFile("/w.txt"); err != nil || string(got) != want {
			t.Fatalf("file = %q, %v; want %q", got, err, want)
		}
	}

	_, err := w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteOpenExisting}, "x")
	wantCode(t, "open existing of a missing file", err, codes.NotFound)
	res, err := w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteCreateNew}, "hello")
	if err != nil || res.Size != 5 || res.CRC32 != crc32.ChecksumIEEE([]byte("hello")) {
		t.Fatalf("create = %+v, %v", res, err)
	}
	_, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteCreateNew}, "x")
	wantCode(t, "create new of an existing file", err, codes.AlreadyExists)
	res, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteOpenExisting, Offset: 5, Verify: true}, " world")
	if err != nil || res.Size != 11 || !res.Verified {
		t.Fatalf("append = %+v, %v", res, err)
	}
	check("hello world")
	if _, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteOpenOrCreate, Offset: 0}, "J"); err != nil {
		t.Fatal(err)
	}
	check("Jello world")
	_, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteOpenExisting, Offset: 12}, "gap")
	wantCode(t, "write past the end", err, codes.InvalidArgument)
	if err = d.RemexTruncateFile(ctx, "/w.txt", 5); err != nil {
		t.Fatal(err)
	}
	check("Jello")
	err = d.RemexTruncateFile(ctx, "/w.txt", 6)
	wantCode(t, "truncate to more", err, codes.InvalidArgument)

	// read-only
	if err = sim.SetAttr("/w.txt", 0x21); err != nil {
		t.Fatal(err)
	}
	_, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteTruncate}, "x")
	wantCode(t, "write to a read-only file", err, codes.FailedPrecondition)
	if err = d.RemexSetFileInfo(ctx, "/w.txt", devices.RemexSetFileInfo{SetAttr: true, AttrMask: 0x01,
		SetTime: true, FDate: 0x5A21, FTime: 0x6000}); err != nil {
		t.Fatal(err)
	}
	e, err := d.RemexStat(ctx, "/W.TXT")
	if err != nil || e.Name != "w.txt" || e.Size != 5 || e.Attr != 0x20 || e.FDate != 0x5A21 || e.FTime != 0x6000 {
		t.Fatalf("stat = %+v, %v", e, err)
	}
	err = d.RemexSetFileInfo(ctx, "/w.txt", devices.RemexSetFileInfo{SetAttr: true, AttrMask: 0x10})
	wantCode(t, "set the folder attribute", err, codes.InvalidArgument)

	// atomic replaces the file, and leaves nothing else behind
	data := testData(30_000, 3)
	res, err = d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteTruncate,
		Size: uint32(len(data)), Atomic: true, Verify: true}, bytes.NewReader(data), nil)
	if err != nil || res.Size != uint32(len(data)) || !res.Verified || res.CRC32 != crc32.ChecksumIEEE(data) {
		t.Fatalf("atomic = %+v, %v", res, err)
	}
	if got, _ := sim.ReadFile("/w.txt"); !bytes.Equal(got, data) {
		t.Fatalf("atomic write did not replace the file")
	}
	if names, _ := sim.Names("/"); len(names) != 1 {
		t.Fatalf("root holds %v", names)
	}
	_, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteCreateNew, Atomic: true}, "x")
	wantCode(t, "atomic create of an existing file", err, codes.AlreadyExists)
	if names, _ := sim.Names("/"); len(names) != 1 {
		t.Fatalf("root holds %v after a failed atomic write", names)
	}
	_, err = w(devices.RemexWriteFileRequest{Path: "/w.txt", Mode: devices.RemexWriteOpenExisting, Atomic: true}, "x")
	wantCode(t, "atomic open existing", err, codes.InvalidArgument)

	// a short reader
	_, err = d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{Path: "/short", Mode: devices.RemexWriteTruncate, Size: 10, Atomic: true},
		strings.NewReader("abc"), nil)
	if err == nil {
		t.Fatalf("a short reader was accepted")
	}
	if names, _ := sim.Names("/"); len(names) != 1 {
		t.Fatalf("root holds %v after a short atomic write", names)
	}
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
}

func TestRemexFS_diskFull(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	sim.SetCardCapacity(4 * remexsim.ClusterSize)
	data := testData(5*remexsim.ClusterSize, 4)
	var last uint32
	_, err := d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{Path: "/big", Mode: devices.RemexWriteTruncate, Size: uint32(len(data))},
		bytes.NewReader(data), func(cur, _ uint32) { last = cur })
	wantCode(t, "write to a full card", err, codes.ResourceExhausted)
	got, _ := sim.ReadFile("/big")
	if len(got) != 4*remexsim.ClusterSize || !bytes.Equal(got, data[:len(got)]) {
		t.Fatalf("card holds %d bytes", len(got))
	}
	if last > uint32(len(got)) || last < uint32(len(got))-4*4096 {
		t.Errorf("progress reached %d of %d written", last, len(got))
	}
	info, err := d.RemexFilesystemInfo(ctx, true)
	if err != nil || info.FreeClusters != 0 || info.TotalClusters != 4 {
		t.Fatalf("info = %+v, %v", info, err)
	}
}

func TestRemexFS_pathOps(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()

	e, err := d.RemexStat(ctx, "/")
	if err != nil || !e.IsDir() || e.Name != "" {
		t.Fatalf("stat / = %+v, %v", e, err)
	}
	err = d.RemexMakeDirectory(ctx, "/a/b/c", false, false)
	wantCode(t, "mkdir without parents", err, codes.NotFound)
	if err = d.RemexMakeDirectory(ctx, "/a/b/c", false, true); err != nil {
		t.Fatal(err)
	}
	if err = d.RemexMakeDirectory(ctx, "/A/B", true, false); err != nil {
		t.Fatalf("mkdir existOK: %v", err)
	}
	err = d.RemexMakeDirectory(ctx, "/", true, false)
	wantCode(t, "mkdir /", err, codes.InvalidArgument)
	if err = sim.WriteFile("/a/f", []byte("1")); err != nil {
		t.Fatal(err)
	}
	err = d.RemexMakeDirectory(ctx, "/a/f", true, false)
	wantCode(t, "mkdir over a file", err, codes.AlreadyExists)

	// moves and renames
	if err = d.RemexRename(ctx, "/a/f", "/a/b/c/g", false); err != nil {
		t.Fatalf("move: %v", err)
	}
	if err = d.RemexRename(ctx, "/a/b/c/g", "/a/b/c/G", false); err != nil {
		t.Fatalf("case-only rename: %v", err)
	}
	if names, _ := sim.Names("/a/b/c"); fmt.Sprint(names) != "[G]" {
		t.Fatalf("names = %v", names)
	}
	_ = sim.WriteFile("/a/h", []byte("22"))
	err = d.RemexRename(ctx, "/a/h", "/a/b/c/g", false)
	wantCode(t, "rename over a file", err, codes.AlreadyExists)
	if err = d.RemexRename(ctx, "/a/h", "/a/b/c/g", true); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got, _ := sim.ReadFile("/a/b/c/G"); string(got) != "22" {
		t.Fatalf("replaced file holds %q", got)
	}
	err = d.RemexRename(ctx, "/a", "/a/b/x", false)
	wantCode(t, "move into a subfolder", err, codes.InvalidArgument)
	err = d.RemexRename(ctx, "/a/b", "/a", true)
	wantCode(t, "replace a folder", err, codes.AlreadyExists)
	err = d.RemexRename(ctx, "/", "/x", false)
	wantCode(t, "rename /", err, codes.InvalidArgument)
	err = d.RemexRemove(ctx, "/")
	wantCode(t, "remove /", err, codes.InvalidArgument)

	// a long listing in several batches
	sim.SetFSLimits(remexsim.FSLimits{MaxHandles: 4, MaxFiles: 1, MaxDirs: 1, MaxPath: 255, MaxIO: 512, MaxCRC: 1000})
	_ = d.Close()
	_, d = newSimDeviceAt(t, sim)
	for i := range 300 {
		_ = sim.WriteFile(fmt.Sprintf("/many/file %03d with a long name.bin", i), []byte{byte(i)})
	}
	batches, total := 0, 0
	err = d.RemexListDirectory(ctx, "/many", func(es []devices.RemexDirEntry) error {
		for i, e := range es {
			if want := fmt.Sprintf("file %03d with a long name.bin", total+i); e.Name != want || e.Size != 1 || e.IsDir() {
				t.Fatalf("entry %d = %+v", total+i, e)
			}
		}
		batches++
		total += len(es)
		return nil
	})
	if err != nil || total != 300 || batches < 10 {
		t.Fatalf("listing: %d entries in %d batches, %v", total, batches, err)
	}
	err = d.RemexListDirectory(ctx, "/many/file 000 with a long name.bin", func([]devices.RemexDirEntry) error { return nil })
	wantCode(t, "list a file", err, codes.NotFound)

	// CRC in pieces of max_crc
	data := testData(10_000, 5)
	_ = sim.WriteFile("/crc", data)
	crc, n, err := d.RemexFileCRC32(ctx, "/crc", 0, 0)
	if err != nil || n != 10_000 || crc != crc32.ChecksumIEEE(data) {
		t.Fatalf("crc = %08X, %d, %v", crc, n, err)
	}
	crc, n, err = d.RemexFileCRC32(ctx, "/crc", 1234, 5678)
	if err != nil || n != 5678 || crc != crc32.ChecksumIEEE(data[1234:1234+5678]) {
		t.Fatalf("crc of a range = %08X, %d, %v", crc, n, err)
	}
	_, _, err = d.RemexFileCRC32(ctx, "/crc", 9000, 2000)
	wantCode(t, "crc past the end", err, codes.OutOfRange)
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
}

func TestRemexFS_busyAndLocked(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	_ = sim.WriteFile("/f", testData(100_000, 6))

	sim.SetMSUActive(true)
	_, err := d.RemexStat(ctx, "/f")
	wantCode(t, "stat during MSU-1", err, codes.Unavailable)
	info, err := d.RemexFilesystemInfo(ctx, false)
	if err != nil || !info.MSU1Active {
		t.Fatalf("info during MSU-1 = %+v, %v", info, err)
	}
	sim.SetMSUActive(false)

	// a read in progress locks the file against writers, removal and renames
	blocked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error)
	go func() {
		_, err := d.RemexReadFile(ctx, "/f", 0, 0, writerFunc(func(p []byte) (int, error) {
			select {
			case <-blocked:
			default:
				close(blocked)
			}
			<-release
			return len(p), nil
		}), nil, nil)
		done <- err
	}()
	<-blocked
	err = d.RemexRemove(ctx, "/f")
	wantCode(t, "remove an open file", err, codes.FailedPrecondition)
	err = d.RemexRename(ctx, "/f", "/g", false)
	wantCode(t, "rename an open file", err, codes.FailedPrecondition)
	_, err = d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{Path: "/f", Mode: devices.RemexWriteTruncate}, nil, nil)
	wantCode(t, "write an open file", err, codes.FailedPrecondition)
	// a second reader is fine
	if _, _, err = d.RemexFileCRC32(ctx, "/f", 0, 10); err != nil {
		t.Fatalf("second reader: %v", err)
	}
	close(release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = d.RemexRemove(ctx, "/f"); err != nil {
		t.Fatal(err)
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestRemexFS_handlesWait runs more transfers at once than the device has
// file slots: the extra ones wait for a handle rather than fail.
func TestRemexFS_handlesWait(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	const files = 6
	data := make([][]byte, files)
	for i := range data {
		data[i] = testData(40_000+i, int64(10+i))
		_ = sim.WriteFile(fmt.Sprintf("/f%d", i), data[i])
	}

	release := make(chan struct{})
	var started sync.WaitGroup
	started.Add(2)
	var mu sync.Mutex
	active := 0
	errs := make(chan error, files)
	for i := range files {
		go func() {
			var buf bytes.Buffer
			first := true
			_, err := d.RemexReadFile(ctx, fmt.Sprintf("/f%d", i), 0, 0, writerFunc(func(p []byte) (int, error) {
				if first {
					first = false
					mu.Lock()
					active++
					if active <= 2 {
						started.Done()
					}
					mu.Unlock()
					<-release
				}
				return buf.Write(p)
			}), nil, nil)
			if err == nil && !bytes.Equal(buf.Bytes(), data[i]) {
				err = fmt.Errorf("file %d: wrong data", i)
			}
			errs <- err
		}()
	}
	started.Wait()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if active != 2 {
		t.Errorf("%d transfers active with 2 file slots", active)
	}
	mu.Unlock()
	if n := sim.OpenHandles(); n != 2 {
		t.Errorf("%d handles open on the device", n)
	}
	// memory requests still go through meanwhile
	if _, err := d.RemexStat(ctx, "/f0"); err != nil {
		t.Fatalf("stat while transfers wait: %v", err)
	}
	close(release)
	for range files {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
}

// TestRemexFS_cancel cancels transfers partway: handles are closed, and an
// atomic write's temporary file is removed.
func TestRemexFS_cancel(t *testing.T) {
	sim, d := newSimDevice(t)
	conns := sim.Stats().Connections

	ctx, cancel := context.WithCancel(context.Background())
	data := testData(200_000, 7)
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(data[:50_000])
		cancel()
		// the writer gives up after the cancel
		_ = pw.CloseWithError(context.Canceled)
	}()
	_, err := d.RemexWriteFile(ctx, devices.RemexWriteFileRequest{Path: "/up.bin", Mode: devices.RemexWriteTruncate,
		Size: uint32(len(data)), Atomic: true}, pr, nil)
	if err == nil {
		t.Fatalf("cancelled write succeeded")
	}
	if names, _ := sim.Names("/"); len(names) != 0 {
		t.Fatalf("root holds %v after a cancelled atomic write", names)
	}

	_ = sim.WriteFile("/down.bin", data)
	ctx, cancel = context.WithCancel(context.Background())
	_, err = d.RemexReadFile(ctx, "/down.bin", 0, 0, writerFunc(func(p []byte) (int, error) {
		cancel()
		return len(p), nil
	}), nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %v", err)
	}
	if n := sim.OpenHandles(); n != 0 {
		t.Errorf("%d handles left open", n)
	}
	if s := sim.Stats(); s.Connections != conns {
		t.Errorf("%d connections, from %d", s.Connections, conns)
	}
}

// TestRemexFS_sessionLost ends the session during a transfer, as a legacy
// command would: the transfer fails with Aborted, and later ones work.
func TestRemexFS_sessionLost(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	data := testData(100_000, 8)
	_ = sim.WriteFile("/f", data)

	_, err := d.RemexReadFile(ctx, "/f", 0, 0, writerFunc(func(p []byte) (int, error) {
		_, unlock, err := d.LockOp(context.Background(), "test")
		if err != nil {
			return 0, err
		}
		defer unlock()
		if d.HasSession() {
			if err = d.Leave(); err != nil {
				return 0, err
			}
		}
		return len(p), nil
	}), nil, nil)
	wantCode(t, "read across a session end", err, codes.Aborted)

	var buf bytes.Buffer
	if _, err = d.RemexReadFile(ctx, "/f", 0, 0, &buf, nil, nil); err != nil || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("read after the session ended: %v", err)
	}
}

// TestRemexFS_watchDuringTransfer uploads and downloads a file while a watch
// runs at 60 fps: the watch keeps running in the same session.
func TestRemexFS_watchDuringTransfer(t *testing.T) {
	sim, d := newSimDevice(t)
	conns := sim.Stats().Connections
	runSimFrames(t, sim)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	events := 0
	watchErr := make(chan error, 1)
	go func() {
		watchErr <- d.WatchMemory(ctx, devices.MemoryWatch{
			Counter: fxpakAddr(simCounter),
			Reads:   []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: 64}},
		}, func(e devices.MemoryWatchEvent) error {
			mu.Lock()
			events++
			mu.Unlock()
			return nil
		})
	}()
	time.Sleep(200 * time.Millisecond)

	data := testData(2<<20, 9)
	for range 2 {
		if _, err := d.PutFile(ctx, "/big.bin", uint32(len(data)), bytes.NewReader(data), nil); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := d.GetFile(ctx, "/big.bin", &buf, nil, nil); err != nil || !bytes.Equal(buf.Bytes(), data) {
			t.Fatalf("GetFile: %v", err)
		}
	}
	mu.Lock()
	before := events
	mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	after := events
	mu.Unlock()
	cancel()
	if err := <-watchErr; err != nil {
		t.Fatalf("watch: %v", err)
	}
	if before < 10 || after <= before {
		t.Errorf("watch events: %d during the transfers, %d after", before, after)
	}
	if s := sim.Stats(); s.Connections != conns {
		t.Errorf("%d connections, from %d; the session should have lasted", s.Connections, conns)
	}
}
