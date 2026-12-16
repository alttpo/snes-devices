package fxpakpro

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
)

// testROM builds a 32 KiB LoROM that boots on an FX Pak Pro and does nothing
// but count frames: its NMI handler increments WRAM $7E:001A (as ALTTP's
// does), so a test can see that it runs. The space the code and header do not
// use is PRNG filler, so a read of the ROM back over USB checks every byte.
func testROM(r *rand.Rand) []byte {
	rom := randBytes(r, 0x8000)
	code := []byte{
		0x78,       // $8000 SEI
		0x18,       // $8001 CLC
		0xFB,       // $8002 XCE         native mode
		0xA9, 0x80, // $8003 LDA #$80
		0x8D, 0x00, 0x42, // $8005 STA $4200   NMI on
		0xCB,       // $8008 WAI
		0x80, 0xFD, // $8009 BRA $8008
		0xEE, 0x1A, 0x00, // $800B INC $001A   NMI: count the frame
		0xAD, 0x10, 0x42, // $800E LDA $4210   acknowledge it
		0x40, // $8011 RTI
	}
	copy(rom, code)
	const nmi, rti, reset = 0x800B, 0x8011, 0x8000

	h := rom[0x7FC0:]
	copy(h[0:21], "SNES-DEVICES TEST ROM")
	h[0x15] = 0x20 // LoROM
	h[0x16] = 0x00 // ROM only
	h[0x17] = 0x05 // 32 KiB
	h[0x18] = 0x00 // no SRAM
	h[0x19] = 0x01 // North America
	h[0x1A] = 0x00
	h[0x1B] = 0x00 // version
	for i := 0x7FE0; i < 0x8000; i += 2 {
		binary.LittleEndian.PutUint16(rom[i:], rti)
	}
	binary.LittleEndian.PutUint16(rom[0x7FEA:], nmi)   // native NMI
	binary.LittleEndian.PutUint16(rom[0x7FFA:], nmi)   // emulation NMI
	binary.LittleEndian.PutUint16(rom[0x7FFC:], reset) // reset

	// checksum: with complement $FFFF and checksum $0000 in place, the two
	// fields add $1FE whatever they hold
	binary.LittleEndian.PutUint16(rom[0x7FDC:], 0xFFFF)
	binary.LittleEndian.PutUint16(rom[0x7FDE:], 0x0000)
	var sum uint16
	for _, b := range rom {
		sum += uint16(b)
	}
	binary.LittleEndian.PutUint16(rom[0x7FDC:], ^sum)
	binary.LittleEndian.PutUint16(rom[0x7FDE:], sum)
	return rom
}

// TestDevice_boot uploads a ROM it builds (testROM) to a test folder of its
// own and boots it: the device must then name it as the running ROM, hold
// exactly its bytes, and run it (the frame counter moves at about 60 Hz). A
// WRAM write is read back while it runs (after the firmware's 10 s hook holdoff). The device returns to the menu
// afterwards.
func TestDevice_boot(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	r := testRand(t)
	dir := newTestDir(t, d, "boot")
	t.Cleanup(func() {
		// before the folder goes: leave the ROM
		if err := d.ResetToMenu(context.Background()); err != nil {
			t.Errorf("ResetToMenu: %v", err)
		}
		time.Sleep(time.Second)
	})

	rom := testROM(r)
	path := dir + "/test.sfc"
	putChecked(t, d, path, rom)

	booted := time.Now()
	if err := d.boot(ctx, path); err != nil {
		t.Fatalf("boot %s: %v", path, err)
	}
	var running string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _, rom, err := d.info(pctx)
		cancel()
		if err == nil && rom == path {
			running = rom
			break
		}
	}
	if running != path {
		t.Fatalf("the device does not report %s running", path)
	}

	read := func(addr uint32, size int) []byte {
		t.Helper()
		rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(addr), Size: size})
		if err != nil {
			t.Fatalf("read $%06X: %v", addr, err)
		}
		return rsp[0].Data
	}
	if got := read(0x000000, len(rom)); !bytes.Equal(got, rom) {
		t.Fatalf("ROM on the device: %s", describeMismatch(got, rom))
	}

	c0 := read(0xF5001A, 1)[0]
	start := time.Now()
	time.Sleep(500 * time.Millisecond)
	c1 := read(0xF5001A, 1)[0]
	fps := float64(c1-c0) / time.Since(start).Seconds()
	t.Logf("frame counter %d -> %d: %.1f frames/s", c0, c1, fps)
	if fps < 45 || fps > 75 {
		t.Fatalf("the ROM's frame counter runs at %.1f frames/s", fps)
	}

	// a WRAM write while it runs, read back (bank $7F, which the ROM never
	// touches). The write runs through the firmware's NMI hook, which its hook
	// holdoff (EnableHookHoldoff, on by default) keeps off for 10 s after a
	// reset, so wait that out.
	if wait := 11*time.Second - time.Since(booted); wait > 0 {
		t.Logf("waiting %v for the hook holdoff", wait.Round(time.Second))
		time.Sleep(wait)
	}
	data := randBytes(r, 64)
	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0xF6F000), Data: data}); err != nil {
		t.Fatalf("WRAM write: %v", err)
	}
	if got := read(0xF6F000, len(data)); !bytes.Equal(got, data) {
		t.Fatalf("WRAM read back %x, wrote %x", got, data)
	}
}
