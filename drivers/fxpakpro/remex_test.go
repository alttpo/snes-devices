package fxpakpro

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/alttpo/snes-devices/remex/remextest"
	"github.com/alttpo/snes/asm"
	"google.golang.org/grpc/codes"
)

// Tests of the Device's use of Remex over the serial port, against
// remextest.FakePort.

func newRemexFakeDevice(t *testing.T, p *remextest.FakePort) *Device {
	t.Helper()
	d := newDevice(&devicePort{Port: p}, t.Name())
	if err := d.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func fxpakAddr(a uint32) devices.AddressTuple {
	return devices.AddressTuple{Address: a, AddressSpace: sni.AddressSpace_FxPakPro, MemoryMapping: sni.MemoryMapping_LoROM}
}

func TestDevice_remexMemory(t *testing.T) {
	p := remextest.NewFakePort()
	for i := range 0x10000 {
		p.Mem[0xE00000+i] = byte(i * 13)
		p.Mem[0xF50000+i] = byte(i * 3)
	}
	p.Cmd[0x2A00-remextest.CMDStart] = 0x42
	d := newRemexFakeDevice(t, p)
	ctx := context.Background()

	if p.Infos != 1 || p.Escapes != 0 {
		t.Fatalf("after Init: infos=%d escapes=%d; want 1, 0", p.Infos, p.Escapes)
	}

	rsp, err := d.MultiReadMemory(ctx,
		devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xE00000), Size: 5000},
		devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xF50010), Size: 1},
		devices.MemoryReadRequest{RequestAddress: fxpakAddr(0x01_002A00), Size: 1},
	)
	if err != nil {
		t.Fatalf("MultiReadMemory: %v", err)
	}
	if !bytes.Equal(rsp[0].Data, p.Mem[0xE00000:0xE00000+5000]) {
		t.Errorf("read 0 mismatch")
	}
	if rsp[1].Data[0] != p.Mem[0xF50010] {
		t.Errorf("read 1 = %x", rsp[1].Data)
	}
	if rsp[2].Data[0] != 0x42 {
		t.Errorf("CMD read = %x", rsp[2].Data)
	}
	if p.Escapes != 1 || p.Breaks != 1 {
		t.Fatalf("escapes=%d breaks=%d; want 1, 1", p.Escapes, p.Breaks)
	}
	// 5000 bytes = 20 regions = 2 inline reads, + 1 inline read of 1 byte
	// shares the second, + 1 CMD read
	if n := p.Requests[remextest.OpRead|15] + p.Requests[remextest.OpRead|6]; n != 2 {
		t.Errorf("inline read requests = %v", p.Requests)
	}

	// writes: SRAM, CMD, and WRAM through the exec hook
	payload := bytes.Repeat([]byte{0xC3}, 700)
	wram := []byte{1, 2, 3, 4}
	_, err = d.MultiWriteMemory(ctx,
		devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xE01000), Data: payload},
		devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0x01_002DF0), Data: []byte{9, 8}},
		devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xF50100), Data: wram},
	)
	if err != nil {
		t.Fatalf("MultiWriteMemory: %v", err)
	}
	if !bytes.Equal(p.Mem[0xE01000:0xE01000+700], payload) {
		t.Errorf("SRAM write mismatch")
	}
	if p.Cmd[0x2DF0-remextest.CMDStart] != 9 || p.Cmd[0x2DF1-remextest.CMDStart] != 8 {
		t.Errorf("CMD write mismatch")
	}
	if len(p.ExeCodes) != 1 {
		t.Fatalf("exec routines installed = %d; want 1", len(p.ExeCodes))
	}
	code := [512]byte{}
	a := asm.NewEmitter(code[:], true)
	GenerateCopyAsm(a, devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xF50100), Data: wram})
	if !bytes.Equal(p.ExeCodes[0][:a.Len()], code[:a.Len()]) {
		t.Errorf("exec routine differs from GenerateCopyAsm output")
	}

	// a legacy command ends the session with $00; the next memory access
	// re-enters without BREAK
	if _, err = d.FetchFields(ctx, sni.Field_DeviceVersion); err != nil {
		t.Fatalf("FetchFields: %v", err)
	}
	if p.Requests[remextest.OpExit] != 1 || p.Infos != 2 {
		t.Fatalf("exits=%d infos=%d; want 1, 2", p.Requests[remextest.OpExit], p.Infos)
	}
	if _, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xE00000), Size: 1}); err != nil {
		t.Fatalf("MultiReadMemory after legacy: %v", err)
	}
	if p.Escapes != 2 || p.Breaks != 1 {
		t.Fatalf("escapes=%d breaks=%d; want 2, 1", p.Escapes, p.Breaks)
	}

	// a device error is non-fatal and leaves the session in place
	_, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0x01_002DFF), Size: 2})
	if err == nil || devices.IsFatal(err) {
		t.Fatalf("bad CMD read = %v; want a non-fatal error", err)
	}
	if _, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xE00000), Size: 1}); err != nil {
		t.Fatalf("read after device error: %v", err)
	}
	if p.Escapes != 2 || d.IsClosed() {
		t.Fatalf("session was not kept: escapes=%d closed=%v", p.Escapes, d.IsClosed())
	}
}

func TestDevice_remexFallsBackToLegacy(t *testing.T) {
	p := remextest.NewFakePort()
	p.NoRemex = true
	remexUnsupported.Delete(t.Name())
	d := newRemexFakeDevice(t, p)
	ctx, unlock, err := d.LockOp(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.EnsureSession(ctx)
	unlock()
	if s != nil || err != nil {
		t.Fatalf("EnsureSession = %v, %v; want nil, nil", s, err)
	}
	if _, ok := remexUnsupported.Load(d.portName); !ok {
		t.Fatalf("port not remembered as legacy-only")
	}
	// the legacy stream is in step, and no second probe happens
	if _, err = d.FetchFields(context.Background(), sni.Field_DeviceVersion); err != nil {
		t.Fatalf("FetchFields: %v", err)
	}
	ctx, unlock, _ = d.LockOp(context.Background(), "test")
	s, err = d.EnsureSession(ctx)
	unlock()
	if s != nil || err != nil || p.Breaks != 1 {
		t.Fatalf("second EnsureSession = %v, %v, breaks=%d", s, err, p.Breaks)
	}
}

// waitFor polls cond, under the fake's lock, until it holds.
func waitFor(t *testing.T, p *remextest.FakePort, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		p.Mu.Lock()
		ok := cond()
		p.Mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDevice_remexWatchMemory(t *testing.T) {
	p := remextest.NewFakePort()
	for i := range 0x400 {
		p.Mem[0xE00000+i] = byte(i * 5)
	}
	p.Mem[0xF50010], p.Mem[0xF50011] = 0x07, 0x09
	p.Mem[0xF5001A] = 0x42
	d := newRemexFakeDevice(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := d.WatchMemory(ctx, devices.MemoryWatch{Counter: fxpakAddr(0xF5001A), CounterBits: 9,
		Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xE00000), Size: 1}}}, nil)
	var coded *devices.CodedError
	if !errors.As(err, &coded) || coded.Code != codes.InvalidArgument || devices.IsFatal(err) {
		t.Fatalf("bad watch = %v; want non-fatal InvalidArgument", err)
	}

	events := make(chan devices.MemoryWatchEvent, 8)
	done := make(chan error, 1)
	go func() {
		done <- d.WatchMemory(ctx, devices.MemoryWatch{
			Counter:      fxpakAddr(0xF5001A),
			CounterBits:  1,
			CounterPhase: 0,
			Reads: []devices.MemoryReadRequest{
				{RequestAddress: fxpakAddr(0xF50010), Size: 2},
				{RequestAddress: fxpakAddr(0xE00000), Size: 300},
			},
		}, func(e devices.MemoryWatchEvent) error {
			events <- e
			return nil
		})
	}()
	waitFor(t, p, "watcher", func() bool { return len(p.Watchers) == 1 })
	if w := p.Watchers[0]; w.BAddr != 0xF5001A || w.K != 1 || w.N != 0 || len(p.Sets[0]) != 3 {
		t.Fatalf("fake watcher = %+v, set = %+v", w, p.Sets[0])
	}

	expect := func(what string) {
		t.Helper()
		select {
		case e := <-events:
			if e.Counter != 0x42 || len(e.Responses) != 2 ||
				!bytes.Equal(e.Responses[0].Data, []byte{7, 9}) ||
				!bytes.Equal(e.Responses[1].Data, p.Mem[0xE00000:0xE00000+300]) ||
				e.Responses[1].RequestAddress.Address != 0xE00000 {
				t.Fatalf("%s: event %+v", what, e)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: no event", what)
		}
	}
	p.Fire(0)
	expect("first event")

	if _, _, err = d.SetSRAMAutoSave(ctx, sni.SRAMAutoSaveMode_SRAMAutoSaveDisable); err != nil {
		t.Fatalf("SetSRAMAutoSave: %v", err)
	}

	// A legacy command ends the session, which clears the device's watchers;
	// the watch and the auto-save override are restored straight after.
	if _, err = d.FetchFields(ctx, sni.Field_DeviceVersion); err != nil {
		t.Fatalf("FetchFields: %v", err)
	}
	waitFor(t, p, "watch restored", func() bool {
		return p.InRemex && len(p.Watchers) == 1 && p.Requests[remextest.OpWatchAdd] == 2 && p.Requests[remextest.OpAutoSave] == 2
	})
	if p.AutoSave != 2 {
		t.Errorf("auto-save state after restore = %d; want 2 (disabled, overridden)", p.AutoSave)
	}
	p.Fire(0)
	expect("event after restore")

	info, err := d.RemexInfo(ctx)
	if err != nil || info.MaxWatches != 16 || info.MaxWatchRegions != 256 || info.SRAMAutoSaveEnabled || !info.SRAMAutoSaveOverridden {
		t.Fatalf("RemexInfo = %+v, %v", info, err)
	}

	// cancelling the stream removes the watcher and its region set
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("WatchMemory after cancel = %v", err)
	}
	waitFor(t, p, "watcher removed", func() bool { return len(p.Watchers) == 0 && len(p.Sets) == 0 })
}

func TestDevice_remexWatchEndsWithDevice(t *testing.T) {
	p := remextest.NewFakePort()
	d := newRemexFakeDevice(t, p)
	done := make(chan error, 1)
	go func() {
		done <- d.WatchMemory(context.Background(), devices.MemoryWatch{
			Counter: fxpakAddr(0xF5001A), CounterBits: 2, CounterPhase: 3,
			Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50000), Size: 16}},
		}, func(devices.MemoryWatchEvent) error { return nil })
	}()
	waitFor(t, p, "watcher", func() bool { return len(p.Watchers) == 1 })
	_ = d.Close()
	select {
	case err := <-done:
		var coded *devices.CodedError
		if !errors.As(err, &coded) || coded.Code != codes.Unavailable {
			t.Fatalf("WatchMemory after Close = %v; want Unavailable", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WatchMemory did not end when the device closed")
	}
}
