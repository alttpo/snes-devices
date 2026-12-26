package fxpaklink

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

type notifications struct {
	mu   sync.Mutex
	list []string
}

func (n *notifications) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.list...)
}

// waitFor waits for a notification whose title starts with the given text.
func (n *notifications) waitFor(t *testing.T, title string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, s := range n.all() {
			if strings.HasPrefix(s, title) {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %q notification; got %q", title, n.all())
	return ""
}

func captureNotifications(t *testing.T) *notifications {
	n := &notifications{}
	SetNotifier(func(title, msg string) {
		n.mu.Lock()
		n.list = append(n.list, title+": "+msg)
		n.mu.Unlock()
	})
	t.Cleanup(func() { SetNotifier(nil) })
	return n
}

// quickPresence makes the console's presence be checked, and its loss reported, quickly.
func quickPresence(t *testing.T) {
	oldFound, oldMissing, oldLost := foundTTL, missingTTL, lostAfter
	foundTTL, missingTTL, lostAfter = 50*time.Millisecond, 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { foundTTL, missingTTL, lostAfter = oldFound, oldMissing, oldLost })
}

func setNoCart(f *fakeLink, noCart bool) {
	f.mu.Lock()
	f.noCart = noCart
	f.mu.Unlock()
}

// detectUntil asks for the device list, as applications do, until the console is or is not found.
func detectUntil(t *testing.T, d *Driver, found bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if devs, _ := d.Detect(); (len(devs) == 1) == found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Detect() never found=%v", found)
}

func TestRadioRefusalTellsWhatToDo(t *testing.T) {
	n := captureNotifications(t)
	f, _, dev := testDevice(t)
	f.mu.Lock()
	// as the Link words it:
	f.refusePut = "radio_active: a file transfer would hold the cart's menu and cut the radio's audio, try again after it ends"
	f.mu.Unlock()

	data := pattern(64 << 10)
	for range 3 { // applications try again by themselves
		if _, err := dev.PutFile(context.Background(), "/games/zelda.sfc", uint32(len(data)), bytes.NewReader(data), nil); err == nil {
			t.Fatal("PutFile() succeeded")
		}
	}

	got := n.all()
	// the reason comes with every try: the report on the transfers is what shows one window for them
	if len(got) != 3 {
		t.Fatalf("%d notifications, want one per try: %q", len(got), got)
	}
	for _, s := range got {
		if !strings.Contains(s, "Turn off the Link's radio") || !strings.Contains(s, "zelda.sfc") {
			t.Errorf("notification = %q", s)
		}
	}
}

func TestOtherRefusalGivesTheLinksReason(t *testing.T) {
	n := captureNotifications(t)
	f, _, dev := testDevice(t)
	f.mu.Lock()
	f.refusePut = "the file is in use"
	f.mu.Unlock()

	data := pattern(1024)
	_, _ = dev.PutFile(context.Background(), "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil)
	if got := n.all(); len(got) != 1 || !strings.Contains(got[0], "a.sfc was not sent. The Link said: the file is in use") {
		t.Errorf("notifications = %q", got)
	}
}

func TestOrdinaryFailuresAreNotNotified(t *testing.T) {
	n := captureNotifications(t)
	_, _, dev := testDevice(t)

	// applications look for files that may not be there:
	_, _ = dev.ReadDirectory(context.Background(), "/missing")
	var out bytes.Buffer
	_, _ = dev.GetFile(context.Background(), "/missing.sfc", &out, nil, nil)
	if got := n.all(); len(got) != 0 {
		t.Errorf("notifications = %q", got)
	}
}

func TestLostConsoleIsNotifiedThenFoundAgain(t *testing.T) {
	quickPresence(t)
	n := captureNotifications(t)
	f, d, dev := testDevice(t)
	if _, err := dev.FetchFields(context.Background(), sni.Field_DeviceName); err != nil {
		t.Fatal(err)
	}
	detectUntil(t, d, true)

	setNoCart(f, true)
	detectUntil(t, d, false)
	lost := n.waitFor(t, "Console lost", 2*time.Second)
	if host := hostName(f.host()); !strings.Contains(lost, host) {
		t.Errorf("%q does not name %s", lost, host)
	}

	setNoCart(f, false)
	detectUntil(t, d, true)
	n.waitFor(t, "Console found again", 2*time.Second)
	if got := n.all(); len(got) != 2 {
		t.Errorf("notifications = %q, want lost then found", got)
	}
}

func TestShortAbsenceIsNotNotified(t *testing.T) {
	quickPresence(t)
	n := captureNotifications(t)
	f, d, dev := testDevice(t)
	if _, err := dev.FetchFields(context.Background(), sni.Field_DeviceName); err != nil {
		t.Fatal(err)
	}
	detectUntil(t, d, true)

	// as while a game boots:
	setNoCart(f, true)
	detectUntil(t, d, false)
	setNoCart(f, false)
	detectUntil(t, d, true)

	time.Sleep(2 * lostAfter)
	if got := n.all(); len(got) != 0 {
		t.Errorf("notifications = %q", got)
	}
}

func TestConsoleNobodyUsesIsNotNotified(t *testing.T) {
	quickPresence(t)
	n := captureNotifications(t)
	f, d, _ := testDevice(t)
	detectUntil(t, d, true)

	setNoCart(f, true)
	detectUntil(t, d, false)
	time.Sleep(2 * lostAfter)
	if got := n.all(); len(got) != 0 {
		t.Errorf("notifications = %q", got)
	}
}

func TestSilentLinkIsLostEvenWhileApplicationsRead(t *testing.T) {
	quickPresence(t)
	old := replyTimeout
	replyTimeout = 300 * time.Millisecond
	defer func() { replyTimeout = old }()
	n := captureNotifications(t)
	f, d, dev := testDevice(t)

	// an application polls memory all the time, as a tracker does, so a request is nearly always running:
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		for ctx.Err() == nil {
			_, _ = dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0xF50010), Size: 16})
		}
	}()
	detectUntil(t, d, true)

	// the Link is unplugged: it says nothing more.
	setSilent(f, true)
	detectUntil(t, d, false)
	n.waitFor(t, "Console lost", 3*time.Second)

	setSilent(f, false)
	detectUntil(t, d, true)
	n.waitFor(t, "Console found again", 3*time.Second)
}

func setSilent(f *fakeLink, silent bool) {
	f.mu.Lock()
	f.silent = silent
	f.mu.Unlock()
}

func TestInterruptedUploadIsNotified(t *testing.T) {
	n := captureNotifications(t)
	f, _, dev := testDevice(t)
	f.mu.Lock()
	f.chaos = func(opcode string) (bool, bool, time.Duration) { return opcode == "PutFile", false, 0 }
	f.mu.Unlock()

	data := pattern(300_000)
	if _, err := dev.PutFile(context.Background(), "/games/zelda.sfc", uint32(len(data)), bytes.NewReader(data), nil); err == nil {
		t.Fatal("PutFile() succeeded although the Link hung up")
	}
	got := n.waitFor(t, "The file was not sent completely", time.Second)
	if !strings.Contains(got, "zelda.sfc") || !strings.Contains(got, "send it again") {
		t.Errorf("notification %q does not name the file and say what to do", got)
	}
}

func TestCancelledUploadIsNotNotified(t *testing.T) {
	n := captureNotifications(t)
	_, _, dev := testDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	data := pattern(1000)
	_, _ = dev.PutFile(ctx, "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil)
	if got := n.all(); len(got) != 0 {
		t.Errorf("notifications = %q; the application gave up by itself", got)
	}
}
