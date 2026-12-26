package fxpaklink

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync/atomic"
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

// A Link that was unplugged sends nothing back, and no error. The check made before a command that cannot be
// repeated, on a connection that sat idle, must notice it in seconds like any other, not after the minute that
// a command is allowed to take.
func TestIdleCheckDoesNotWaitAsLongAsACommand(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()
	oldIdle, oldReply, oldSync := idleProbeAfter, replyTimeout, syncTimeout
	idleProbeAfter, replyTimeout, syncTimeout = 0, 300*time.Millisecond, 20*time.Second
	defer func() { idleProbeAfter, replyTimeout, syncTimeout = oldIdle, oldReply, oldSync }()

	if _, err := dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}

	// the first Info, which is the check, is never answered:
	var ignored atomic.Bool
	f.mu.Lock()
	f.chaos = func(opcode string) (bool, bool, time.Duration) {
		return false, opcode == "Info" && ignored.CompareAndSwap(false, true), 0
	}
	f.mu.Unlock()

	start := time.Now()
	if err := dev.ResetSystem(ctx); err != nil {
		t.Fatalf("ResetSystem() = %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the command waited %v for a Link that did not answer the check", took)
	}
}

// "Disconnect SNES" in the menu must not wait for a request that the Link is not answering.
func TestDisconnectAllDoesNotWaitForAHungRequest(t *testing.T) {
	f, d, dev := testDevice(t)
	ctx := context.Background()
	old := replyTimeout
	replyTimeout = 20 * time.Second
	defer func() { replyTimeout = old }()

	read := devices.MemoryReadRequest{RequestAddress: pak(0x1000), Size: 16}
	if _, err := dev.MultiReadMemory(ctx, read); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.silent = true
	f.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := dev.MultiReadMemory(ctx, read)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond) // the read is waiting for its reply

	start := time.Now()
	d.DisconnectAll()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("DisconnectAll waited %v", took)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("the read succeeded on a silent Link")
		}
	case <-time.After(3 * time.Second):
		t.Error("the read is still waiting after the device was closed")
	}
}

// The real Link closes the connection, without a reason, when asked to remove or rename what is not there or to
// take a name that is taken. Everything sharing that connection loses it, so the driver looks first.
func TestRemoveAndRenameLookFirst(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()
	f.mu.Lock()
	f.dirs["/games"] = true
	f.files["/games/a.sfc"] = []byte{1}
	f.files["/games/b.sfc"] = []byte{2}
	f.mu.Unlock()

	sent := func(opcode string) int {
		n := 0
		for _, l := range f.logged() {
			if strings.HasPrefix(l, opcode+" ") {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		what string
		do   func() error
		want string
	}{
		{"remove a missing file", func() error { return dev.RemoveFile(ctx, "/games/none.sfc") }, "does not exist"},
		{"rename a missing file", func() error { return dev.RenameFile(ctx, "/games/none.sfc", "x.sfc") }, "does not exist"},
		{"rename onto a name that is taken", func() error { return dev.RenameFile(ctx, "/games/a.sfc", "b.sfc") }, "already exists"},
		{"rename onto a name that differs by capitals only from another file", func() error { return dev.RenameFile(ctx, "/games/a.sfc", "B.SFC") }, "already exists"},
		{"remove from a missing folder", func() error { return dev.RemoveFile(ctx, "/nowhere/a.sfc") }, "no such directory"},
	} {
		err := c.do()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one saying %q", c.what, err, c.want)
		}
	}
	if sent("Remove")+sent("Rename") != 0 {
		t.Errorf("a command that could only fail reached the Link: %q", f.logged())
	}

	// what is there goes through, also when only the capitals change:
	if err := dev.RenameFile(ctx, "/games/a.sfc", "A.sfc"); err != nil {
		t.Errorf("a change of capitals: %v", err)
	}
	if err := dev.RemoveFile(ctx, "/games/A.sfc"); err != nil {
		t.Errorf("remove: %v", err)
	}
	if sent("Remove") != 1 || sent("Rename") != 1 {
		t.Errorf("requests = %q", f.logged())
	}
}

func TestParseHostsSkipsWhatCannotBeReached(t *testing.T) {
	got := parseHosts("0]0, :80, host:, [::1], ok.local:99")
	want := []string{"host:23074", "[::1]:23074", "ok.local:99"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseHosts() = %q, want %q", got, want)
	}
}
