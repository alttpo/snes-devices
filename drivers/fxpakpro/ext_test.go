package fxpakpro

// Tests of the USB protocol extensions against fxpaksim, over TCP. None of
// them touch hardware.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/drivers/fxpakpro/fxpaksim"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

func newSim(t *testing.T) (*fxpaksim.Device, *Device) {
	t.Helper()
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return sim, d
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if got := devices.CodeOf(err); got != code {
		t.Fatalf("got %v (%v), want code %v", got, err, code)
	}
	if devices.IsFatal(err) {
		t.Fatalf("error is fatal: %v", err)
	}
}

// extCapsFiles is every filesystem bit this firmware has.
const extCapsFiles = extCapCRC | extCapCRCLength | extCapFileOff | extCapFileLen |
	extCapMove | extCapStat | extCapStatVolume | extCapTruncate | extCapSetInfo

// crcOne is FileCRC32 of one file's range; a status other than OK is an
// error with code NotFound or OutOfRange.
func crcOne(ctx context.Context, d *Device, p string, offset, length uint32) (devices.FileCRC32Result, error) {
	res, err := d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, []devices.FileCRC32File{{Path: p, Offset: offset, Length: length}})
	if err != nil {
		return devices.FileCRC32Result{}, err
	}
	switch res[0].Status {
	case sni.FileCRC32Status_FileCRC32StatusOK:
		return res[0], nil
	case sni.FileCRC32Status_FileCRC32StatusNotFound:
		return res[0], devices.WithCode(codes.NotFound, fmt.Errorf("%s: %v", p, res[0].Status))
	default:
		return res[0], devices.WithCode(codes.OutOfRange, fmt.Errorf("%s: %v", p, res[0].Status))
	}
}

func fx(addr uint32) devices.AddressTuple {
	return devices.AddressTuple{Address: addr, AddressSpace: sni.AddressSpace_FxPakPro}
}

func TestExt_opcodes(t *testing.T) {
	if OpCRC != 0x10 || OpSTAT != 0x11 || OpWATCH_END != 0x18 || FlagEXT != 0x20 {
		t.Fatalf("OpCRC $%02x OpSTAT $%02x OpWATCH_END $%02x FlagEXT $%02x", OpCRC, OpSTAT, OpWATCH_END, FlagEXT)
	}
}

// Firmware without the extensions (upstream, sd2snes+) answers INFO+EXT with
// a plain INFO: no marker, so no extensions, whatever its other bytes hold.
func TestExt_infoPlain(t *testing.T) {
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.NoExtInfo = true
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if d.ext != (extInfo{}) {
		t.Fatalf("ext %+v", d.ext)
	}

	// sd2snes+'s plain INFO: counters at 12-15, 'UIN1' at 388
	rsp := make([]byte, 512)
	copy(rsp, "USBA\x0f")
	copy(rsp[12:], []byte{3, 0, 1, 0})
	copy(rsp[16:], "/roms/game.sfc")
	copy(rsp[388:], "UIN1\x01\x02\x03\x04")
	if e := parseExtInfo(rsp); e != (extInfo{}) {
		t.Fatalf("plain INFO parsed as %+v", e)
	}
}

// INFO+EXT records: one per value; unknown tags are skipped, area 2 is
// read, integers of any width 1-8 parse, and records that do not fit their
// area are ignored.
func TestExt_infoRecords(t *testing.T) {
	usb := []byte{
		0x01, 8, 0, 0, 0, 0, 0, 0, 0x1F, 0xFB,
		0x02, 1, 1,
		0x03, 1, 16,
		0x04, 2, 1, 0,
	}
	want := extInfo{caps: 0x1FFB, version: 1, maxWatchers: 16, maxRegions: 256}
	reply := func(area1, area2 []byte) []byte {
		r := make([]byte, 512)
		copy(r, "USBA\x0f")
		copy(r[16:], extInfoMark)
		copy(r[24:252], area1)
		copy(r[388:], area2)
		return r
	}
	cat := func(bs ...[]byte) (out []byte) {
		for _, b := range bs {
			out = append(out, b...)
		}
		return
	}
	overrun := []byte{0x42, 250} // runs past the end of area 1
	tail := make([]byte, 124-6)  // fills area 2 up to 6 bytes before its end
	// caps only: CRC and FILEOFF, as a fork with part of the extensions
	crcOnly := []byte{0x01, 1, 0x09}

	for _, tc := range []struct {
		name         string
		area1, area2 []byte
		want         extInfo
	}{
		{"first", usb, nil, want},
		{"reversed", cat(usb[16:], usb[13:16], usb[10:13], usb[:10]), nil, want},
		{"after unknown tags", cat([]byte{0x42, 3, 1, 2, 3, 0x80, 0}, usb), nil, want},
		{"in area 2", []byte{0x42, 1, 7}, usb, want},
		{"split across areas", usb[:13], usb[13:], want},
		{"narrow and wide integers", []byte{0x01, 2, 0x1F, 0xFB, 0x02, 4, 0, 0, 0, 1, 0x03, 8, 0, 0, 0, 0, 0, 0, 0, 16, 0x04, 3, 0, 1, 0},
			nil, want},
		{"caps only", crcOnly, nil, extInfo{caps: 0x09}},
		{"watch without limits", []byte{0x01, 2, 0x08, 0x01}, nil, extInfo{caps: 0x01}},
		{"empty and too wide records", cat([]byte{0x01, 0, 0x02, 9, 0, 0, 0, 0, 0, 0, 0, 0, 1}, usb[13:]), nil,
			extInfo{maxWatchers: 16, maxRegions: 256}},
		{"after a record past the area end", cat(overrun), nil, extInfo{}},
		{"area 2 after an overrun in area 1", overrun, usb, want},
		{"past the end of area 2", nil, cat([]byte{0x42, byte(len(tail) - 2)}, tail[2:], usb), extInfo{}},
		{"after the end tag", cat([]byte{0x00}, usb), nil, extInfo{}},
		{"none", nil, nil, extInfo{}},
	} {
		if got := parseExtInfo(reply(tc.area1, tc.area2)); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// the simulator with other firmware's records around ours
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.ExtInfoRecords1 = []byte{0x42, 4, 'U', 'I', 'N', '1'}
	sim.ExtInfoRecords2 = []byte{0x43, 2, 1, 2}
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if d.ext != (extInfo{caps: fxpaksim.Caps, version: 1, maxWatchers: 16, maxRegions: 256}) {
		t.Fatalf("ext %+v", d.ext)
	}
}

// A firmware that reports only some of the extensions: $10 CRC and FILEOFF,
// as sd2snes+ would if it answered INFO+EXT. The driver uses those and
// refuses the rest, though the simulator would execute them.
func TestExt_partialCaps(t *testing.T) {
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.ExtInfoOnly = []byte{0x01, 1, byte(extCapCRC | extCapFileOff)}
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := ctxT(t)

	data := make([]byte, 150_000)
	for i := range data {
		data[i] = byte(i * 13)
	}
	if err = sim.WriteFile("/a.bin", data); err != nil {
		t.Fatal(err)
	}

	// CRC to the end of the file needs no length; key mode is not there
	r, err := crcOne(ctx, d, "/a.bin", 0, 0)
	if err != nil || r.Length != uint32(len(data)) || r.CRC32 != crc32.ChecksumIEEE(data) {
		t.Fatalf("whole: %+v %v", r, err)
	}
	r, err = crcOne(ctx, d, "/a.bin", 100, 0)
	if err != nil || r.Length != uint32(len(data)-100) || r.CRC32 != crc32.ChecksumIEEE(data[100:]) {
		t.Fatalf("tail: %+v %v", r, err)
	}
	_, err = crcOne(ctx, d, "/a.bin", 0, 10)
	wantCode(t, err, codes.Unimplemented)
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeKey, []devices.FileCRC32File{{Path: "/a.bin"}})
	wantCode(t, err, codes.Unimplemented)
	var n uint32

	// GET+EXT from an offset to the end; a length needs FILELEN
	var buf bytes.Buffer
	if n, err = d.ReadFile(ctx, "/a.bin", 1000, 0, &buf, nil, nil); err != nil || !bytes.Equal(buf.Bytes(), data[1000:]) {
		t.Fatalf("read: %d %v", n, err)
	}
	_, err = d.ReadFile(ctx, "/a.bin", 1000, 10, &buf, nil, nil)
	wantCode(t, err, codes.Unimplemented)

	// PUT+EXT; truncating, renaming and a verify of a short range are not there
	part := []byte("patch")
	if _, err = d.WriteFile(ctx, devices.WriteFileRequest{Path: "/a.bin", Offset: 10, Size: uint32(len(part))}, bytes.NewReader(part), nil); err != nil {
		t.Fatal(err)
	}
	copy(data[10:], part)
	if got, _ := sim.ReadFile("/a.bin"); !bytes.Equal(got, data) {
		t.Fatal("file contents differ")
	}
	for _, req := range []devices.WriteFileRequest{
		{Path: "/b.bin", Size: 5, Truncate: true},
		{Path: "/b.bin", Size: 5, Truncate: true, Atomic: true},
		{Path: "/a.bin", Offset: 10, Size: 5, Verify: true},
	} {
		_, err = d.WriteFile(ctx, req, bytes.NewReader(part), nil)
		wantCode(t, err, codes.Unimplemented)
	}

	_, err = d.StatFile(ctx, "/a.bin", false)
	wantCode(t, err, codes.Unimplemented)
	wantCode(t, d.MoveFile(ctx, "/a.bin", "/c.bin", false), codes.Unimplemented)
	wantCode(t, d.TruncateFile(ctx, "/a.bin", 0), codes.Unimplemented)
	_, err = d.WatchInfo(ctx)
	wantCode(t, err, codes.Unimplemented)
	caps := capabilitiesFor(d.ext, true)
	for _, c := range []sni.DeviceCapability{sni.DeviceCapability_FileCRC32, sni.DeviceCapability_ReadFile, sni.DeviceCapability_WriteFile} {
		if ok, _ := devices.CheckCapabilities([]sni.DeviceCapability{c}, caps); !ok {
			t.Fatalf("CRC+FILEOFF firmware lacks %v", c)
		}
	}
	for _, c := range caps {
		if _, ok := extCapsFor[c]; ok {
			switch c {
			case sni.DeviceCapability_FileCRC32, sni.DeviceCapability_ReadFile, sni.DeviceCapability_WriteFile:
			default:
				t.Fatalf("CRC+FILEOFF firmware gets %v", c)
			}
		}
	}
}

func TestExt_info(t *testing.T) {
	_, d := newSim(t)
	if d.ext != (extInfo{caps: fxpaksim.Caps, version: 1, maxWatchers: 16, maxRegions: 256}) {
		t.Fatalf("ext %+v", d.ext)
	}
	wi, err := d.WatchInfo(ctxT(t))
	if err != nil || wi.MaxWatchers != 16 || wi.MaxRegions != 256 || wi.FrameBudget == 0 {
		t.Fatalf("%+v %v", wi, err)
	}
	for _, c := range capabilitiesFor(extInfo{}, true) {
		if _, ok := extCapsFor[c]; ok {
			t.Fatalf("legacy firmware gets %v", c)
		}
	}
	// this firmware has all of them but key mode
	caps := capabilitiesFor(d.ext, true)
	for c := range extCapsFor {
		ok, _ := devices.CheckCapabilities([]sni.DeviceCapability{c}, caps)
		if ok != (c != sni.DeviceCapability_FileCRC32Key) {
			t.Fatalf("%v: %v", c, ok)
		}
	}
}

func TestExt_files(t *testing.T) {
	sim, d := newSim(t)
	ctx := ctxT(t)

	data := make([]byte, 200_000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	var progress []uint32
	res, err := d.WriteFile(ctx, devices.WriteFileRequest{Path: "/roms/game.sfc", Size: uint32(len(data)), Truncate: true, Atomic: true, Verify: true},
		bytes.NewReader(data), func(cur, total uint32) { progress = append(progress, cur) })
	if devices.CodeOf(err) != codes.FailedPrecondition && err != nil {
		// /roms does not exist yet: the PUT fails with FR_NO_PATH
		t.Logf("first write: %v", err)
	}
	if err == nil {
		t.Fatal("write into a missing folder succeeded")
	}
	wantCode(t, err, codes.NotFound)

	if err = d.MakeDirectory(ctx, "/roms"); err != nil {
		t.Fatal(err)
	}
	res, err = d.WriteFile(ctx, devices.WriteFileRequest{Path: "/roms/game.sfc", Size: uint32(len(data)), Truncate: true, Atomic: true, Verify: true},
		bytes.NewReader(data), func(cur, total uint32) { progress = append(progress, cur) })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Verified || res.CRC32 != crc32.ChecksumIEEE(data) {
		t.Fatalf("%+v", res)
	}
	if got, _ := sim.ReadFile("/roms/game.sfc"); !bytes.Equal(got, data) {
		t.Fatal("file contents differ")
	}
	if sim.Exists("/roms/.game.sfc.tmp") {
		t.Fatal("temporary file left behind")
	}
	if len(progress) == 0 || progress[len(progress)-1] != uint32(len(data)) {
		t.Fatalf("progress %v", progress[max(0, len(progress)-3):])
	}

	st, err := d.StatFile(ctx, "/roms/game.sfc", true)
	if err != nil || st.Size != uint32(len(data)) || st.IsDir() || st.TotalClusters == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = d.StatFile(ctx, "/", false)
	if err != nil || !st.IsDir() {
		t.Fatalf("%+v %v", st, err)
	}
	_, err = d.StatFile(ctx, "/nope", false)
	wantCode(t, err, codes.NotFound)

	// ranged read, and a read to the end
	var buf bytes.Buffer
	var size uint32
	n, err := d.ReadFile(ctx, "/roms/game.sfc", 1000, 5000, &buf, func(s uint32) { size = s }, nil)
	if err != nil || n != 5000 || size != 5000 || !bytes.Equal(buf.Bytes(), data[1000:6000]) {
		t.Fatalf("n %d size %d %v", n, size, err)
	}
	buf.Reset()
	n, err = d.ReadFile(ctx, "/roms/game.sfc", 199_990, 0, &buf, nil, nil)
	if err != nil || n != 10 || !bytes.Equal(buf.Bytes(), data[199_990:]) {
		t.Fatalf("n %d %v", n, err)
	}
	buf.Reset()
	n, err = d.ReadFile(ctx, "/roms/game.sfc", uint32(len(data)), 0, &buf, nil, nil)
	if err != nil || n != 0 {
		t.Fatalf("read at the end: n %d %v", n, err)
	}
	_, err = d.ReadFile(ctx, "/roms/game.sfc", uint32(len(data))+1, 0, &buf, nil, nil)
	wantCode(t, err, codes.OutOfRange)

	// CRC across several requests
	r, err := crcOne(ctx, d, "/roms/game.sfc", 0, 0)
	if err != nil || r.Length != uint32(len(data)) || r.Size != uint32(len(data)) || r.CRC32 != crc32.ChecksumIEEE(data) {
		t.Fatalf("crc %+v %v", r, err)
	}
	r, err = crcOne(ctx, d, "/roms/game.sfc", 70000, 100)
	if err != nil || r.Offset != 70000 || r.Length != 100 || r.CRC32 != crc32.ChecksumIEEE(data[70000:70100]) {
		t.Fatalf("crc %+v %v", r, err)
	}
	// a mid-file range longer than one command's budget, and to the end from an offset
	r, err = crcOne(ctx, d, "/roms/game.sfc", 1000, 150_000)
	if err != nil || r.CRC32 != crc32.ChecksumIEEE(data[1000:151000]) {
		t.Fatalf("crc %+v %v", r, err)
	}
	r, err = crcOne(ctx, d, "/roms/game.sfc", 3, 0)
	if err != nil || r.Length != uint32(len(data))-3 || r.CRC32 != crc32.ChecksumIEEE(data[3:]) {
		t.Fatalf("crc %+v %v", r, err)
	}
	// a range past the end stops there; an offset past it is a read error
	r, err = crcOne(ctx, d, "/roms/game.sfc", 199_999, 2)
	if err != nil || r.Length != 1 || r.CRC32 != crc32.ChecksumIEEE(data[199_999:]) {
		t.Fatalf("crc %+v %v", r, err)
	}
	_, err = crcOne(ctx, d, "/roms/game.sfc", 200_001, 0)
	wantCode(t, err, codes.OutOfRange)

	// resume: append at the end, then a bad offset
	more := []byte("appended")
	if _, err = d.WriteFile(ctx, devices.WriteFileRequest{Path: "/roms/game.sfc", Offset: uint32(len(data)), Size: uint32(len(more))}, bytes.NewReader(more), nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := sim.ReadFile("/roms/game.sfc"); !bytes.Equal(got, append(append([]byte(nil), data...), more...)) {
		t.Fatal("append differs")
	}
	_, err = d.WriteFile(ctx, devices.WriteFileRequest{Path: "/roms/game.sfc", Offset: 1 << 20, Size: 1000}, bytes.NewReader(make([]byte, 1000)), nil)
	wantCode(t, err, codes.OutOfRange)
	// the device is still in step
	if _, _, _, err = d.info(ctx); err != nil {
		t.Fatal(err)
	}

	if err = d.TruncateFile(ctx, "/roms/game.sfc", 100); err != nil {
		t.Fatal(err)
	}
	err = d.TruncateFile(ctx, "/roms/game.sfc", 101)
	wantCode(t, err, codes.InvalidArgument)

	if err = d.SetFileInfo(ctx, "/roms/game.sfc", devices.SetFileInfo{SetTime: true, FatDate: 0x5A21, FatTime: 0x6000, SetAttr: true, FatAttributes: 1, FatAttributesMask: 1}); err != nil {
		t.Fatal(err)
	}
	if fdate, ftime, attr, _ := sim.Stat("/roms/game.sfc"); fdate != 0x5A21 || ftime != 0x6000 || attr != 0x21 {
		t.Fatalf("%04x %04x %02x", fdate, ftime, attr)
	}
	err = d.TruncateFile(ctx, "/roms/game.sfc", 0)
	wantCode(t, err, codes.FailedPrecondition)
	_ = d.SetFileInfo(ctx, "/roms/game.sfc", devices.SetFileInfo{SetAttr: true, FatAttributes: 0, FatAttributesMask: 1})

	// move into another folder, with and without replace
	if err = d.MakeDirectory(ctx, "/saves"); err != nil {
		t.Fatal(err)
	}
	if err = sim.WriteFile("/saves/game.srm", []byte("old")); err != nil {
		t.Fatal(err)
	}
	err = d.MoveFile(ctx, "/roms/game.sfc", "/saves/game.srm", false)
	wantCode(t, err, codes.AlreadyExists)
	if err = d.MoveFile(ctx, "/roms/game.sfc", "/saves/game.srm", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := sim.ReadFile("/saves/game.srm"); len(got) != 100 || sim.Exists("/roms/game.sfc") {
		t.Fatalf("moved file %d bytes", len(got))
	}
}

func TestExt_sram(t *testing.T) {
	sim, d := newSim(t)
	ctx := ctxT(t)
	on, over, err := d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveDisable)
	if err != nil || on || !over || sim.AutoSave() != 2 {
		t.Fatalf("%v %v %v", on, over, err)
	}
	if err = d.SyncSRAM(ctx); err != nil {
		t.Fatal(err)
	}
	sim.SetSRAM(false)
	wantCode(t, d.SyncSRAM(ctx), codes.FailedPrecondition)
	on, over, err = d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveFollowConfig)
	if err != nil || !on || over {
		t.Fatalf("%v %v %v", on, over, err)
	}
	// closing the port clears the override
	if _, _, err = d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveDisable); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	deadline := time.Now().Add(2 * time.Second)
	for sim.AutoSave() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if sim.AutoSave() != 1 {
		t.Fatalf("auto-save %d after close", sim.AutoSave())
	}
}

// watchEvents runs a watch until it has n events, delivering them on the
// returned channel.
type watchRun struct {
	events chan devices.MemoryWatchEvent
	cancel context.CancelFunc
	done   chan error
}

func startWatch(t *testing.T, d *Device, w devices.MemoryWatch) *watchRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &watchRun{events: make(chan devices.MemoryWatchEvent, 1000), cancel: cancel, done: make(chan error, 1)}
	started := make(chan struct{})
	var once sync.Once
	go func() {
		r.done <- d.WatchMemory(ctx, w, func(e devices.MemoryWatchEvent) error {
			r.events <- e
			return nil
		})
		once.Do(func() { close(started) })
	}()
	// wait until the session has this watch's counter
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-r.done:
			t.Fatalf("watch ended: %v", err)
		default:
		}
		if d.watch.active() && d.watchHas(w) {
			return r
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("watch did not start")
	return nil
}

// watchHas reports whether the open session serves a watch with w's key.
func (d *Device) watchHas(w devices.MemoryWatch) bool {
	d.watch.mu.Lock()
	defer d.watch.mu.Unlock()
	for _, s := range d.watch.subs {
		if s.key.counter == w.Counter.Address && s.key.bits == w.CounterBits && s.key.phase == w.CounterPhase {
			// registered; the session follows before WatchMemory delivers
			return true
		}
	}
	return false
}

func (r *watchRun) next(t *testing.T) devices.MemoryWatchEvent {
	t.Helper()
	select {
	case e := <-r.events:
		return e
	case err := <-r.done:
		t.Fatalf("watch ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return devices.MemoryWatchEvent{}
}

func (r *watchRun) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("watch returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop")
	}
}

// waitSession waits until the simulator's session has n watchers.
func waitSession(t *testing.T, sim *fxpaksim.Device, n int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		open, counters, regions := sim.WatchSession()
		if (n == 0 && !open) || (open && len(counters) == n) {
			return regions
		}
		time.Sleep(time.Millisecond)
	}
	open, counters, _ := sim.WatchSession()
	t.Fatalf("session open %v with %d watchers, want %d", open, len(counters), n)
	return nil
}

const counterAddr = 0xF50012

func TestExt_watchMerge(t *testing.T) {
	sim, d := newSim(t)
	sim.SetCounter(counterAddr)
	ctx := ctxT(t)

	// two clients on the same counter with overlapping and adjacent reads,
	// and one every 4th frame
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0xF50100), Size: 300}, {RequestAddress: fx(0xF50012), Size: 1},
	}})
	b := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0xF50200), Size: 300}, {RequestAddress: fx(0xF50110), Size: 16},
	}})
	c := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), CounterBits: 2, CounterPhase: 1, Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0xE00000), Size: 8},
	}})
	regions := waitSession(t, sim, 2)
	// $F50012+1, then $F50100-$F5032B (556 bytes: 3 regions); and the SRAM read
	if regions[0] != 4 || regions[1] != 1 {
		t.Fatalf("regions %v", regions)
	}

	for f := 0; f < 8; f++ {
		sim.Frame(func(mem []byte) {
			for i := 0xF50100; i < 0xF50400; i++ {
				mem[i] = byte(i + f)
			}
			mem[0xE00000] = byte(f)
		})
	}
	mem := make([]byte, 1<<24)
	sim.Read(0, mem)
	for i := 0; i < 8; i++ {
		ea, eb := a.next(t), b.next(t)
		if ea.Counter != eb.Counter || ea.Skipped != 0 {
			t.Fatalf("counters %d %d skipped %d", ea.Counter, eb.Counter, ea.Skipped)
		}
		if len(ea.Responses) != 2 || len(ea.Responses[0].Data) != 300 || ea.Responses[1].Data[0] != ea.Counter {
			t.Fatalf("event a %d", len(ea.Responses))
		}
		if len(eb.Responses) != 2 || len(eb.Responses[0].Data) != 300 || len(eb.Responses[1].Data) != 16 {
			t.Fatalf("event b")
		}
		if i == 7 {
			if !bytes.Equal(ea.Responses[0].Data, mem[0xF50100:0xF50100+300]) || !bytes.Equal(eb.Responses[1].Data, mem[0xF50110:0xF50120]) {
				t.Fatal("event data differs from memory")
			}
		}
	}
	for i := 0; i < 2; i++ {
		e := c.next(t)
		if e.Counter&3 != 1 || len(e.Responses[0].Data) != 8 {
			t.Fatalf("event c %+v", e)
		}
	}

	// memory reads and writes inside the session do not end it
	before := sim.Stats().Sessions
	rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(0xF50100), Size: 1000},
		devices.MemoryReadRequest{RequestAddress: fx(0x01002C00), Size: 4})
	if err != nil || !bytes.Equal(rsp[0].Data, mem[0xF50100:0xF50100+1000]) {
		t.Fatalf("read in session: %v", err)
	}
	big := make([]byte, 40000)
	for i := range big {
		big[i] = byte(i * 3)
	}
	if _, err = d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0xE00100), Data: big},
		devices.MemoryWriteRequest{RequestAddress: fx(0x01000010), Data: []byte{9, 8, 7}}); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(big))
	sim.Read(0xE00100, got)
	cmd := make([]byte, 3)
	sim.ReadCMD(0x10, cmd)
	if !bytes.Equal(got, big) || !bytes.Equal(cmd, []byte{9, 8, 7}) {
		t.Fatal("write in session differs")
	}
	if s := sim.Stats(); s.Sessions != before || s.Commands[0x02] != 0 || s.Commands[0x03] != 0 {
		t.Fatalf("sessions %d -> %d, VGET %d VPUT %d", before, s.Sessions, s.Commands[0x02], s.Commands[0x03])
	}

	// a file command ends the session and the watches get it back
	if _, err = d.StatFile(ctx, "/", false); err != nil {
		t.Fatal(err)
	}
	waitSession(t, sim, 2)
	if s := sim.Stats(); s.Sessions != before+1 {
		t.Fatalf("sessions %d -> %d", before, s.Sessions)
	}
	sim.Frame(nil)
	sim.Frame(nil)
	if e := a.next(t); e.Skipped != 0 {
		t.Fatalf("skipped %d", e.Skipped)
	}

	// stopping c leaves one watcher; stopping b changes the regions
	c.stop(t)
	waitSession(t, sim, 1)
	b.stop(t)
	if r := waitSession(t, sim, 1); r[0] != 3 {
		t.Fatalf("regions after b stopped %v", r)
	}
	a.stop(t)
	waitSession(t, sim, 0)

	// without watches, reads go out as VGET again
	if _, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(0xF50100), Size: 10}); err != nil {
		t.Fatal(err)
	}
	if sim.Stats().Commands[0x02] == 0 {
		t.Fatal("no VGET without watches")
	}
}

func TestExt_watchSkipsAndLimits(t *testing.T) {
	sim, d := newSim(t)
	sim.SetCounter(counterAddr)

	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0xF50000), Size: 2}}})
	waitSession(t, sim, 1)
	// the counter jumps by 5: 4 values passed over
	sim.Frame(func(mem []byte) { mem[counterAddr] += 4 })
	if e := a.next(t); e.Skipped != 4 {
		t.Fatalf("skipped %d", e.Skipped)
	}

	// 16 distinct counters at most
	var runs []*watchRun
	for i := 1; i < 16; i++ {
		runs = append(runs, startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr + uint32(i))}))
	}
	waitSession(t, sim, 16)
	err := d.WatchMemory(ctxT(t), devices.MemoryWatch{Counter: fx(0xF50100)}, func(devices.MemoryWatchEvent) error { return nil })
	wantCode(t, err, codes.ResourceExhausted)
	// sharing a counter is fine
	runs = append(runs, startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr + 1)}))
	for _, r := range runs {
		r.stop(t)
	}

	// 256 regions at most
	err = d.WatchMemory(ctxT(t), devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0x100000), Size: 256 * 256}}},
		func(devices.MemoryWatchEvent) error { return nil })
	wantCode(t, err, codes.ResourceExhausted)
	a.stop(t)
}

// A watcher can fire on a byte of the CMD space and read WRAM, or fire on
// WRAM and read the CMD space.
func TestExt_watchCMD(t *testing.T) {
	sim, d := newSim(t)
	sim.SetCounter(counterAddr)
	ctx := ctxT(t)
	sim.Write(0xF50300, []byte{1, 2, 3, 4})

	// fires when $2C00 becomes 0 (k = 8, n = 0)
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(0x01002C00), CounterBits: 8, Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0xF50300), Size: 4},
	}})
	// fires on every frame (k = 0)
	b := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0x01002C10), Size: 3},
	}})
	waitSession(t, sim, 2)
	if _, counters, _ := sim.WatchSession(); !slices.Contains(counters, 0x01002C00) || !slices.Contains(counters, counterAddr) {
		t.Fatalf("counters %x", counters)
	}

	// set $2C00 as a host arming code would; then the SNES clears it
	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0x01002C10), Data: []byte{7, 8, 9}},
		devices.MemoryWriteRequest{RequestAddress: fx(0x01002C00), Data: []byte{0x42}}); err != nil {
		t.Fatal(err)
	}
	sim.Frame(nil)
	if e := b.next(t); len(e.Responses) != 1 || !bytes.Equal(e.Responses[0].Data, []byte{7, 8, 9}) {
		t.Fatalf("event b %+v", e)
	}
	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0x01002C00), Data: []byte{0}}); err != nil {
		t.Fatal(err)
	}
	sim.Frame(nil)
	if e := a.next(t); e.Counter != 0 || e.Skipped != 0 || len(e.Responses) != 1 || !bytes.Equal(e.Responses[0].Data, []byte{1, 2, 3, 4}) {
		t.Fatalf("event a %+v", e)
	}
	select {
	case e := <-a.events:
		t.Fatalf("a fired on $42 too: %+v", e)
	default:
	}

	// one watch reads one space; the CMD space ends at $FFFF
	for _, w := range []devices.MemoryWatch{
		{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0x01002C00), Size: 1}, {RequestAddress: fx(0xF50000), Size: 1}}},
		{Counter: fx(0x01010000)},
		{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0x0100FFFF), Size: 2}}},
	} {
		err := d.WatchMemory(ctx, w, func(devices.MemoryWatchEvent) error { return nil })
		wantCode(t, err, codes.InvalidArgument)
	}
	a.stop(t)
	b.stop(t)
}

func TestExt_watchDeviceLost(t *testing.T) {
	sim, d := newSim(t)
	sim.SetCounter(counterAddr)
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr)})
	waitSession(t, sim, 1)
	_ = sim.Close()
	select {
	case err := <-a.done:
		if !devices.IsFatal(err) || !errors.Is(err, errSessionLost) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not end")
	}
	if !d.IsClosed() {
		t.Fatal("device not closed")
	}
}

func TestExt_watchRate(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	sim, d := newSim(t)
	sim.SetCounter(counterAddr)
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0xF50000), Size: 8192}}})
	waitSession(t, sim, 1)
	stop := make(chan struct{})
	go sim.Run(stop, nil)

	// memory requests interleaved with events at 60 fps
	ctx := ctxT(t)
	n, skipped := 0, uint32(0)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(0xF50000), Size: 64}); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case e := <-a.events:
				n++
				skipped += e.Skipped
				continue
			default:
			}
			break
		}
	}
	close(stop)
	t.Logf("%d events, %d skipped in 1 s", n, skipped)
	if n < 50 || skipped > 0 {
		t.Fatalf("%d events, %d skipped", n, skipped)
	}
	a.stop(t)
}

func TestExt_tcpDriver(t *testing.T) {
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	sim.SetCounter(counterAddr)
	drv := NewTCPDriver([]string{sim.Addr(), "127.0.0.1:1"})

	devs, err := drv.Detect()
	if err != nil || len(devs) != 1 || devs[0].Uri.Host != sim.Addr() {
		t.Fatalf("%+v %v", devs, err)
	}
	if ok, _ := devices.CheckCapabilities([]sni.DeviceCapability{sni.DeviceCapability_WatchMemory, sni.DeviceCapability_StatFile, sni.DeviceCapability_WriteFile}, devs[0].Capabilities); !ok {
		t.Fatalf("caps %v", devs[0].Capabilities)
	}

	u := devs[0].Uri
	dev := drv.Device(&u)
	defer dev.Close()
	ctx := ctxT(t)
	wi, err := dev.WatchInfo(ctx)
	if err != nil || wi.MaxWatchers != 16 {
		t.Fatalf("%+v %v", wi, err)
	}

	// while the device is open, detection still lists it
	if devs, _ = drv.Detect(); len(devs) != 1 {
		t.Fatalf("%d devices while open", len(devs))
	}

	wctx, cancel := context.WithCancel(ctx)
	got := make(chan devices.MemoryWatchEvent, 10)
	done := make(chan error, 1)
	go func() {
		done <- dev.WatchMemory(wctx, devices.MemoryWatch{Counter: fx(counterAddr), Reads: []devices.MemoryReadRequest{{RequestAddress: fx(0xF50000), Size: 4}}},
			func(e devices.MemoryWatchEvent) error { got <- e; return nil })
	}()
	waitSession(t, sim, 1)
	sim.Frame(nil)
	select {
	case e := <-got:
		if len(e.Responses) != 1 || len(e.Responses[0].Data) != 4 {
			t.Fatalf("%+v", e)
		}
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitSession(t, sim, 0)
}

type failingReader struct{ n int }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, errors.New("client went away")
	}
	k := min(len(p), r.n)
	r.n -= k
	return k, nil
}

func TestExt_writeReaderFails(t *testing.T) {
	sim, d := newSim(t)
	ctx := ctxT(t)
	_, err := d.WriteFile(ctx, devices.WriteFileRequest{Path: "/x.bin", Size: 5000, Truncate: true}, &failingReader{n: 1500}, nil)
	if err == nil || devices.IsFatal(err) {
		t.Fatalf("got %v", err)
	}
	if got, _ := sim.ReadFile("/x.bin"); len(got) != 5000 {
		t.Fatalf("%d bytes", len(got))
	}
	if _, err = d.StatFile(ctx, "/x.bin", false); err != nil {
		t.Fatal(err)
	}
}
