package fxpaklink

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
)

func TestUncheckedFileIsNotReportedAsUnsent(t *testing.T) {
	n := captureNotifications(t)
	link, _, dev := testDevice(t)
	link.mu.Lock()
	link.refuseGet = "radio_active: a file transfer would cut the radio's audio"
	link.mu.Unlock()

	_, err := dev.PutFile(context.Background(), "/games/zelda.sfc", 100, bytes.NewReader(pattern(100)), nil)
	if err == nil || !strings.Contains(err.Error(), "the file was sent, but could not be checked: the link refused: radio_active") {
		t.Fatalf("PutFile() = %v", err)
	}
	got := n.waitFor(t, "The file was not checked", time.Second)
	if !strings.Contains(got, "zelda.sfc was sent, but SNI could not check it. Turn off the Link's radio") {
		t.Fatalf("notification %q", got)
	}
	if len(n.all()) != 1 {
		t.Fatalf("notifications %q", n.all())
	}
}

func TestAbandonedRequestKeepsTheConnection(t *testing.T) {
	link := newFakeLink(t)
	dev := newDevice(link.host())
	defer dev.Close()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	read := devices.MemoryReadRequest{RequestAddress: pak(0x100), Size: 4}

	for i := 0; i < 40; i++ {
		if _, err := dev.MultiReadMemory(context.Background(), read); err != nil {
			t.Fatal(err)
		}
		if _, err := dev.MultiReadMemory(gone, read); err == nil {
			t.Fatal("an abandoned read succeeded")
		}
		if _, err := dev.ReadDirectory(gone, "/"); err == nil {
			t.Fatal("an abandoned listing succeeded")
		}
	}
	connections := 0
	for _, l := range link.logged() {
		if strings.HasPrefix(l, "AppVersion") {
			connections++
		}
	}
	if connections != 1 {
		t.Fatalf("%d connections, want 1", connections)
	}
}

func TestAbandonedWRAMWriteIsTakenBack(t *testing.T) {
	link := newFakeLink(t)
	link.runExec = false // at the menu: nothing runs the routine
	dev := newDevice(link.host())
	defer dev.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err := dev.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: pak(0xF50010), Data: []byte{7}})
	if err == nil {
		t.Fatal("the write succeeded")
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.cmd[execBuffer] != 0 {
		t.Fatalf("the routine is still armed: %#x", link.cmd[execBuffer])
	}
}

func TestRefusedReadDoesNotFailTheOthers(t *testing.T) {
	link := newFakeLink(t)
	link.mu.Lock()
	link.refuseAddr = "dead00"
	link.mu.Unlock()
	dev := newDevice(link.host())
	defer dev.Close()

	dev.busy <- struct{}{} // so that both reads wait for the same round
	read := func(address uint32) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := dev.MultiReadMemory(context.Background(),
				devices.MemoryReadRequest{RequestAddress: pak(address), Size: 4})
			done <- err
		}()
		return done
	}
	good, bad := read(0x100), read(0xDEAD00)
	time.Sleep(100 * time.Millisecond)
	dev.unlock()

	if err := <-good; err != nil {
		t.Errorf("the good read failed: %v", err)
	}
	if err := <-bad; err == nil || !strings.Contains(err.Error(), "bad address") {
		t.Errorf("the refused read returned %v", err)
	}
}

func TestPingDuringLongDownload(t *testing.T) {
	old := ioTimeout
	ioTimeout = 300 * time.Millisecond
	t.Cleanup(func() { ioTimeout = old })
	link, _, dev := testDevice(t)
	data := pattern(9000)
	link.mu.Lock()
	link.files["/big.bin"] = data
	link.slowGet = 200 * time.Millisecond
	link.mu.Unlock()

	var got bytes.Buffer
	if _, err := dev.GetFile(context.Background(), "/big.bin", &got, nil, nil); err != nil {
		t.Fatalf("GetFile() = %v after %d bytes", err, got.Len())
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("GetFile() returned other data")
	}
}

func TestAddressTakenByAnotherServerIsForgotten(t *testing.T) {
	other := newFakeLink(t)
	other.appVersion = "SNI-v0.0.99"
	const name = "moved.invalid:23074"
	rememberAddress(name, other.host())
	t.Cleanup(func() { forgetAddress(name) })

	if _, _, err := connect(context.Background(), name); err == nil {
		t.Fatal("connected to an SNI server")
	}
	if addr, ok := rememberedAddress(name); ok {
		t.Fatalf("still remembers %s", addr)
	}
}
