package fxpakpro

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// TestHW_stock checks the driver against a real FX Pak Pro running stock
// firmware, without the USB protocol extensions (upstream v1.11.2 or
// v1.12.0): skipped unless FXPAK_HW_STOCK is set. The extensions must be
// reported missing and refused without sending anything, while the legacy
// commands keep working. Works from the menu or in a game. Files go to a new
// folder of its own (newTestDir), with PRNG data.
func TestHW_stock(t *testing.T) {
	if os.Getenv("FXPAK_HW_STOCK") == "" {
		t.Skip("FXPAK_HW_STOCK is not set")
	}
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r, err := d.infoResult(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("firmware %q on %q, rom %q", r.version, r.device, r.rom)
	if d.ext.caps != 0 || d.ext.maxWatchers != 0 || d.ext.maxRegions != 0 {
		t.Fatalf("stock firmware reported extensions: %+v", d.ext)
	}
	wantLS := lsFlagsForVersion(r.version)
	if d.ext.lsFlags != wantLS {
		t.Fatalf("lsFlags $%02X, want $%02X", d.ext.lsFlags, wantLS)
	}
	t.Logf("lsFlags $%02X", d.ext.lsFlags)

	// Detect reports what the opened port's firmware has
	descs, err := driver.Detect()
	if err != nil {
		t.Fatal(err)
	}
	if len(descs) == 0 {
		t.Fatal("no device")
	}
	caps := descs[0].Capabilities
	for c := range extCapsFor {
		if slices.Contains(caps, c) {
			t.Errorf("Detect reports %v", c)
		}
	}
	for c := range lsFlagsFor {
		if got, want := slices.Contains(caps, c), wantLS != 0; got != want {
			t.Errorf("Detect: %v reported %v, want %v", c, got, want)
		}
	}
	for _, c := range []sni.DeviceCapability{sni.DeviceCapability_ReadMemory, sni.DeviceCapability_WriteMemory,
		sni.DeviceCapability_ReadDirectory, sni.DeviceCapability_PutFile, sni.DeviceCapability_GetFile,
		sni.DeviceCapability_RenameFile, sni.DeviceCapability_RemoveFile, sni.DeviceCapability_BootFile} {
		if !slices.Contains(caps, c) {
			t.Errorf("Detect lacks %v", c)
		}
	}

	// every extension is refused at once, with Unimplemented
	unimpl := func(name string, err error) {
		t.Helper()
		if err == nil || !errors.Is(err, errUnsupported) || devices.CodeOf(err) != codes.Unimplemented {
			t.Errorf("%s: %v, want Unimplemented", name, err)
		}
	}
	_, err = d.StatFile(ctx, "/sd2snes", false)
	unimpl("StatFile", err)
	unimpl("MoveFile", d.MoveFile(ctx, "/a", "/b", false))
	unimpl("SetFileInfo", d.SetFileInfo(ctx, "/a", devices.SetFileInfo{SetTime: true}))
	unimpl("TruncateFile", d.TruncateFile(ctx, "/a", 0))
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, []devices.FileCRC32File{{Path: "/a"}})
	unimpl("FileCRC32", err)
	_, err = d.ReadFile(ctx, "/a", 0, 0, &bytes.Buffer{}, nil, nil)
	unimpl("ReadFile", err)
	_, err = d.WriteFile(ctx, devices.WriteFileRequest{Path: "/a", Size: 1}, bytes.NewReader([]byte{0}), nil)
	unimpl("WriteFile", err)
	_, _, err = d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveDisable)
	unimpl("SetSRAMAutoSave", err)
	unimpl("SyncSRAM", d.SyncSRAM(ctx))
	_, err = d.WatchInfo(ctx)
	unimpl("WatchInfo", err)
	unimpl("WatchMemory", d.WatchMemory(ctx, devices.MemoryWatch{Counter: fx(0xF5001A),
		Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0xF50000), Size: 16}}},
		func(devices.MemoryWatchEvent) error { return nil }))
	if d.IsClosed() {
		t.Fatal("the device was closed")
	}

	// legacy memory: WRAM and a 64 KiB read, twice, the same
	read := func(addr uint32, size int) []byte {
		t.Helper()
		rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(addr), Size: size})
		if err != nil {
			t.Fatal(err)
		}
		return rsp[0].Data
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		read(0xF50000, 64)
	}
	t.Logf("WRAM read 64 B: %v each", time.Since(start)/100)
	start = time.Now()
	a := read(0xF50000, 0x10000)
	t.Logf("WRAM read 64 KiB: %v", time.Since(start))
	if len(a) != 0x10000 {
		t.Fatalf("read %d bytes", len(a))
	}

	// legacy files
	dir := newTestDir(t, d, "stock")
	data := randBytes(testRand(t), 300_001)
	start = time.Now()
	n, err := d.PutFile(ctx, dir+"/a.bin", uint32(len(data)), bytes.NewReader(data), nil)
	// n counts the zero padding up to a 512-byte block
	if err != nil || n < uint32(len(data)) {
		t.Fatalf("PutFile %d %v", n, err)
	}
	t.Logf("PutFile 300001 B: %v", time.Since(start))
	if err = d.RenameFile(ctx, dir+"/a.bin", "b.bin"); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	start = time.Now()
	if _, err = d.GetFile(ctx, dir+"/b.bin", &got, nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("GetFile 300001 B: %v", time.Since(start))
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("GetFile: %d bytes, contents differ", got.Len())
	}
	ents, err := d.ReadDirectory(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range ents {
		if e.Name != "b.bin" {
			continue
		}
		found = true
		if wantLS == 0 {
			if e.Size != nil || e.FatDate != nil || e.FatTime != nil || e.FatAttributes != nil {
				t.Errorf("file info from firmware without LS flags: %+v", e)
			}
		} else if e.Size == nil || *e.Size != uint32(len(data)) || e.FatDate == nil || e.FatTime == nil || e.FatAttributes == nil {
			t.Errorf("file info: %+v", e)
		} else {
			t.Logf("b.bin: size %d date $%04X time $%04X attr $%02X", *e.Size, *e.FatDate, *e.FatTime, *e.FatAttributes)
		}
	}
	if !found {
		t.Fatalf("b.bin not listed: %+v", ents)
	}
	if err = d.RemoveFile(ctx, dir+"/b.bin"); err != nil {
		t.Fatal(err)
	}
	if len(listing(t, d, dir)) != 0 {
		t.Fatalf("%s is not empty after the rm", dir)
	}
	if b := read(0xF50000, 0x10000); len(b) != 0x10000 {
		t.Fatal("read after the file operations")
	}
}
