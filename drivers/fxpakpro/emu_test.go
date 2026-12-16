package fxpakpro

// A test of the driver against an emulated FXPAK served over TCP, such as
// snes9x's: skipped unless FXPAK_EMU names its address (host:port). The
// emulator must run a game whose NMI handler counts frames in WRAM $001A,
// as the test ROM of snes9x's fxpak/boot_test.py --serve does. Files go to
// a new folder in the root of its SD card, removed again afterwards.

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

func TestEmu(t *testing.T) {
	addr := os.Getenv("FXPAK_EMU")
	if addr == "" {
		t.Skip("FXPAK_EMU is not set")
	}
	d, err := openTCPDevice(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	runDeviceSuite(t, d, 0xF51F00, 0xF5001A)
}

// TestHW runs the same suite against a real FXPAK Pro over USB serial:
// skipped unless FXPAK_HW is set (1 for the first detected device, or a
// port path). The console must run a game with a frame counter in WRAM;
// FXPAK_HW_COUNTER (default $F5001A, ALTTP's) and FXPAK_HW_SCRATCH (default
// $F67F00, ALTTP $7F7F00) override the addresses. The scratch bytes are restored after.
func TestHW(t *testing.T) {
	hw := os.Getenv("FXPAK_HW")
	if hw == "" {
		t.Skip("FXPAK_HW is not set")
	}
	var d *Device
	if hw == "1" {
		d = openExactDevice(t)
	} else {
		gendev, err := driver.openDevice(&url.URL{Scheme: driverName, Path: hw})
		if err != nil {
			t.Fatal(err)
		}
		d = gendev.(*Device)
	}
	defer d.Close()
	envAddr := func(name string, def uint32) uint32 {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.ParseUint(v, 0, 32)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return uint32(n)
		}
		return def
	}
	runDeviceSuite(t, d, envAddr("FXPAK_HW_SCRATCH", 0xF67F00), envAddr("FXPAK_HW_COUNTER", 0xF5001A))
}

func runDeviceSuite(t *testing.T, d *Device, scratch, counter uint32) {
	var err error
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if !d.ext.has(extCapsFilesystemExt | extCapSRAM | extCapWatch) {
		t.Fatalf("ext %+v", d.ext)
	}

	// memory: WRAM through VGET/VPUT, restoring the scratch bytes afterwards
	want := []byte("emu-test")
	orig, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(scratch), Size: len(want)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := d.MultiWriteMemory(context.Background(), devices.MemoryWriteRequest{RequestAddress: fx(scratch), Data: orig[0].Data}); err != nil {
			t.Errorf("restore scratch: %v", err)
		}
	}()
	start := time.Now()
	if _, err = d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(scratch), Data: want}); err != nil {
		t.Fatal(err)
	}
	t.Logf("WRAM write (exec hook) %v", time.Since(start))
	rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(scratch), Size: len(want)},
		devices.MemoryReadRequest{RequestAddress: fx(0x007FC0), Size: 21})
	if err != nil || !bytes.Equal(rsp[0].Data, want) {
		t.Fatalf("%v %q", err, rsp[0].Data)
	}
	t.Logf("ROM title %q", rsp[1].Data)

	// files
	dir := fmt.Sprintf("/emu-test-%d", time.Now().UnixNano())
	if err = d.MakeDirectory(ctx, dir); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 300_000)
	for i := range data {
		data[i] = byte(i*13 + i>>8)
	}
	start = time.Now()
	res, err := d.WriteFile(ctx, devices.WriteFileRequest{Path: dir + "/a.bin", Size: uint32(len(data)), Truncate: true, Atomic: true, Verify: true},
		bytes.NewReader(data), nil)
	if err != nil || !res.Verified || res.CRC32 != crc32.ChecksumIEEE(data) {
		t.Fatalf("%+v %v", res, err)
	}
	t.Logf("WriteFile %d bytes, atomic and verified: %v", len(data), time.Since(start))
	st, err := d.StatFile(ctx, dir+"/a.bin", true)
	if err != nil || st.Size != uint32(len(data)) || st.TotalClusters == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	var buf bytes.Buffer
	if n, err := d.ReadFile(ctx, dir+"/a.bin", 12345, 100_000, &buf, nil, nil); err != nil || n != 100_000 || !bytes.Equal(buf.Bytes(), data[12345:112345]) {
		t.Fatalf("ReadFile %d %v", n, err)
	}
	buf.Reset()
	if n, err := d.GetFile(ctx, dir+"/a.bin", &buf, nil, nil); err != nil || n != uint32(len(data)) || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("GetFile %d %v", n, err)
	}
	// a range CRC across the device's per-command budget, and a verified write in the middle
	if crc, _, err := d.FileCRC32(ctx, dir+"/a.bin", 7, 250_000); err != nil || crc != crc32.ChecksumIEEE(data[7:250_007]) {
		t.Fatalf("crc %08x %v", crc, err)
	}
	patch := bytes.Repeat([]byte{0xA5}, 5000)
	if res, err := d.WriteFile(ctx, devices.WriteFileRequest{Path: dir + "/a.bin", Offset: 100_000, Size: uint32(len(patch)), Verify: true},
		bytes.NewReader(patch), nil); err != nil || !res.Verified {
		t.Fatalf("%+v %v", res, err)
	}
	copy(data[100_000:], patch)
	if crc, n, err := d.FileCRC32(ctx, dir+"/a.bin", 0, 0); err != nil || n != uint32(len(data)) || crc != crc32.ChecksumIEEE(data) {
		t.Fatalf("crc %08x n %d %v", crc, n, err)
	}
	if err = d.TruncateFile(ctx, dir+"/a.bin", 1000); err != nil {
		t.Fatal(err)
	}
	if crc, _, err := d.FileCRC32(ctx, dir+"/a.bin", 0, 0); err != nil || crc != crc32.ChecksumIEEE(data[:1000]) {
		t.Fatalf("crc %08x %v", crc, err)
	}
	if _, err = d.PutFile(ctx, dir+"/b.bin", 3, bytes.NewReader([]byte("abc")), nil); err != nil {
		t.Fatal(err)
	}
	err = d.MoveFile(ctx, dir+"/a.bin", dir+"/b.bin", false)
	wantCode(t, err, codes.AlreadyExists)
	if err = d.MoveFile(ctx, dir+"/a.bin", dir+"/b.bin", true); err != nil {
		t.Fatal(err)
	}
	entries, err := d.ReadDirectory(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if fmt.Sprint(names) != "[. .. b.bin]" {
		t.Fatalf("ls %v", names)
	}
	_, err = d.StatFile(ctx, dir+"/a.bin", false)
	wantCode(t, err, codes.NotFound)
	if err = d.RemoveFile(ctx, dir+"/b.bin"); err != nil {
		t.Fatal(err)
	}
	if err = d.RemoveFile(ctx, dir); err != nil {
		t.Fatal(err)
	}

	// SRAM control
	if en, over, err := d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveDisable); err != nil || en || !over {
		t.Fatalf("auto-save off: %v %v %v", en, over, err)
	}
	if err = d.SyncSRAM(ctx); err != nil {
		t.Fatal(err)
	}
	// following the config, auto-save is whatever the card's config.yml says
	if en, over, err := d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveFollowConfig); err != nil || over {
		t.Fatalf("auto-save default: %v %v %v", en, over, err)
	} else {
		t.Logf("auto-save per config: %v", en)
	}

	// watches: every frame, and every 4th, with reads during them
	wi, err := d.WatchInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", wi)
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(counter), Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0xF50000), Size: 2048}, {RequestAddress: fx(counter), Size: 1},
	}})
	b := startWatch(t, d, devices.MemoryWatch{Counter: fx(counter), CounterBits: 2, CounterPhase: 3})
	start = time.Now()
	var skipped uint32
	var last uint8
	for i := 0; i < 120; i++ {
		e := a.next(t)
		if i > 0 && e.Counter != last+1 {
			t.Errorf("counter %d after %d", e.Counter, last)
		}
		last = e.Counter
		skipped += e.Skipped
		if len(e.Responses) != 2 || len(e.Responses[0].Data) != 2048 || e.Responses[1].Data[0] != e.Counter {
			t.Fatalf("event %+v", e.Responses[1])
		}
		if i%30 == 0 {
			if _, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(scratch), Size: 8}); err != nil {
				t.Fatal(err)
			}
		}
	}
	el := time.Since(start)
	t.Logf("120 events in %v (%.1f/s), %d skipped", el, 120/el.Seconds(), skipped)
	for i := 0; i < 5; i++ {
		if e := b.next(t); e.Counter&3 != 3 {
			t.Fatalf("every 4th: counter %d", e.Counter)
		}
	}
	a.stop(t)
	b.stop(t)
}
