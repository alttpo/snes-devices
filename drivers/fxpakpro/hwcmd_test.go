package fxpakpro

// A watch on the CMD space against a real FXPAK with a game running
// (FXPAK_HW=1): TestExt_watchCMD's scenario, with a real exec-hook routine
// clearing $2C00.

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
)

func TestHW_watchCMD(t *testing.T) {
	if os.Getenv("FXPAK_HW") != "1" {
		t.Skip("FXPAK_HW is not set to 1")
	}
	d := openExactDevice(t)
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const scratch = 0xF67F00 // WRAM, as TestHW's scratch
	const counter = 0xF5001A // ALTTP's frame counter
	long := make([]byte, 4)
	binary.LittleEndian.PutUint32(long, 0x7E0000+scratch-0xF50000)
	// the NMI exec hook runs this at $2C00: mark the scratch byte, clear $2C00
	code := append(append([]byte{
		0x08,       // php
		0xE2, 0x20, // sep #$20
		0xA9, 0x5A, // lda #$5A
		0x8F, // sta long scratch
	}, long[:3]...),
		0xA9, 0x00, // lda #$00
		0x8F, 0x00, 0x2C, 0x00, // sta $002C00
		0x28,             // plp
		0x6C, 0xEA, 0xFF, // jmp ($FFEA)
	)

	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(scratch), Data: []byte{0}}); err != nil {
		t.Fatal(err)
	}

	// fires when $2C00 becomes 0 (k = 8, n = 0), reading WRAM
	a := startWatch(t, d, devices.MemoryWatch{Counter: fx(0x01002C00), CounterBits: 8, Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(scratch), Size: 1},
	}})
	// fires on every frame, reading the CMD space
	b := startWatch(t, d, devices.MemoryWatch{Counter: fx(counter), Reads: []devices.MemoryReadRequest{
		{RequestAddress: fx(0x01002C01), Size: len(code) - 1},
	}})

	// the routine, then its first byte, which arms it
	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0x01002C01), Data: code[1:]}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: fx(0x01002C00), Data: code[:1]}); err != nil {
		t.Fatal(err)
	}
	armed := time.Now()

	e := a.next(t)
	if len(e.Responses) != 1 || !bytes.Equal(e.Responses[0].Data, []byte{0x5A}) {
		t.Fatalf("CMD watch event %+v", e)
	}
	t.Logf("$2C00 cleared by the SNES; event %v after arming, counter %d, skipped %d", time.Since(armed), e.Counter, e.Skipped)

	// the frame watch reads the routine back from the CMD space
	deadline := time.After(2 * time.Second)
	for {
		var e devices.MemoryWatchEvent
		select {
		case e = <-b.events:
		case <-deadline:
			t.Fatal("the frame watch never read the routine")
		}
		if len(e.Responses) == 1 && bytes.Equal(e.Responses[0].Data, code[1:]) {
			break
		}
	}

	// once: $2C00 stays 0
	time.Sleep(200 * time.Millisecond)
	select {
	case e := <-a.events:
		t.Fatalf("CMD watch fired again: %+v", e)
	default:
	}
	a.stop(t)
	b.stop(t)

	got, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: fx(0x01002C00), Size: 1})
	if err != nil || len(got) != 1 || !bytes.Equal(got[0].Data, []byte{0}) {
		t.Fatalf("$2C00 after the routine: %+v %v", got, err)
	}
}
