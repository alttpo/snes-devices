package remex

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

// TestRemexTCP runs against an emulated FXPAK on TCP, such as snes9x-remex's
// with ALTTP running:
//
//	SNES9X_REMEX_HOOK_HOLDOFF_MS=0 snes9x-gtk alttp.sfc   (Remex is on 127.0.0.1:24940 by default)
//	SNES_DEVICES_REMEX_HOST=127.0.0.1:24940 go test ./drivers/remex -run TestRemexTCP -v
func TestRemexTCP(t *testing.T) {
	host := os.Getenv("SNES_DEVICES_REMEX_HOST")
	if host == "" {
		t.Skip("SNES_DEVICES_REMEX_HOST is not set")
	}

	dev, err := testDriver.openDevice(&url.URL{Scheme: driverName, Host: host})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	d := dev.(*Device)
	defer d.Close()
	ctx := context.Background()

	fields, err := d.FetchFields(ctx, sni.Field_DeviceVersion)
	if err != nil {
		t.Fatalf("FetchFields: %v", err)
	}
	t.Logf("firmware %s", fields[0])

	// read ROM header and all of WRAM's first bank in one pipelined batch
	t0 := time.Now()
	rsp, err := d.MultiReadMemory(ctx,
		devices.MemoryReadRequest{RequestAddress: fxpakAddr(0x007FC0), Size: 21},
		devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xF50000), Size: 0x10000},
	)
	if err != nil {
		t.Fatalf("MultiReadMemory: %v", err)
	}
	dt := time.Since(t0)
	t.Logf("ROM title %q; 64 KiB WRAM read in %v (%.0f KiB/s)", rsp[0].Data, dt, 64/dt.Seconds())

	// round-trip latency of small reads
	t0 = time.Now()
	for range 50 {
		if _, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xF50010), Size: 2}); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("small read round trip: %v", time.Since(t0)/50)

	// write SRAM and read it back
	pattern := []byte("SNI Remex write test!!")
	orig, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xE01F00), Size: len(pattern)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xE01F00), Data: pattern}); err != nil {
		t.Fatalf("write SRAM: %v", err)
	}
	back, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xE01F00), Size: len(pattern)})
	if err != nil || !bytes.Equal(back[0].Data, pattern) {
		t.Fatalf("SRAM read back = %q, %v", back[0].Data, err)
	}
	_, _ = d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xE01F00), Data: orig[0].Data})

	// WRAM write through the NMI exec hook: $7F:FF00 is unused by most games
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wram := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	if _, err = d.MultiWriteMemory(wctx, devices.MemoryWriteRequest{RequestAddress: fxpakAddr(0xF6FF00), Data: wram}); err != nil {
		t.Fatalf("write WRAM: %v", err)
	}
	back, err = d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fxpakAddr(0xF6FF00), Size: 4})
	if err != nil || !bytes.Equal(back[0].Data, wram) {
		t.Fatalf("WRAM read back = %x, %v", back[0].Data, err)
	}

	info, err := d.RemexInfo(ctx)
	if err != nil {
		t.Fatalf("RemexInfo: %v", err)
	}
	t.Logf("%+v", info)

	// watch the low byte of ALTTP's frame counter, $7E:001A, every other frame
	wctx, wcancel := context.WithTimeout(ctx, time.Second)
	defer wcancel()
	n := 0
	err = d.WatchMemory(wctx, devices.MemoryWatch{
		Counter:      fxpakAddr(0xF5001A),
		CounterBits:  1,
		CounterPhase: 0,
		Reads: []devices.MemoryReadRequest{
			{RequestAddress: fxpakAddr(0xF50010), Size: 2},
			{RequestAddress: fxpakAddr(0xF50000), Size: 300},
		},
	}, func(e devices.MemoryWatchEvent) error {
		n++
		if e.Counter&1 != 0 || len(e.Responses) != 2 || len(e.Responses[0].Data) != 2 || len(e.Responses[1].Data) != 300 {
			t.Errorf("event %+v", e)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WatchMemory: %v", err)
	}
	t.Logf("%d watch events in 1 s (every other frame)", n)
	if n < 15 || n > 35 {
		t.Errorf("unexpected event count %d", n)
	}

	// every frame: counterBits 0 fires on each change of the counter. ALTTP
	// bumps $1A once per game frame, so lag frames show as a step of 2.
	const dur = 3 * time.Second
	wctx, wcancel = context.WithTimeout(ctx, dur)
	defer wcancel()
	n, frames, skipped := 0, 0, uint32(0)
	var last uint8
	err = d.WatchMemory(wctx, devices.MemoryWatch{
		Counter: fxpakAddr(0xF5001A),
		Reads:   []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50000), Size: 0x400}},
	}, func(e devices.MemoryWatchEvent) error {
		if n > 0 {
			frames += int(e.Counter - last)
		}
		n++
		last = e.Counter
		skipped += e.Skipped
		return nil
	})
	if err != nil {
		t.Fatalf("WatchMemory: %v", err)
	}
	t.Logf("counterBits 0: %d events in %v (%.1f/s), covering %d game frames, %d skipped",
		n, dur, float64(n)/dur.Seconds(), frames, skipped)
	if skipped != 0 || n < frames || float64(n) < dur.Seconds()*50 {
		t.Errorf("counterBits 0: %d events for %d game frames, %d skipped; want one per frame, about 60/s", n, frames, skipped)
	}
}
