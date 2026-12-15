package fxpaklink

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func setDamage(f *fakeLink, damage func([]byte) []byte) {
	f.mu.Lock()
	f.damage = damage
	f.mu.Unlock()
}

func TestSentFileIsReadBackAndChecked(t *testing.T) {
	link, _, dev := testDevice(t)
	data := pattern(70_000)
	n, err := dev.PutFile(context.Background(), "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil)
	if err != nil || n != uint32(len(data)) {
		t.Fatalf("PutFile() = %d, %v", n, err)
	}
	if !slices.ContainsFunc(link.logged(), func(l string) bool { return strings.HasPrefix(l, "GetFile") && strings.HasSuffix(l, " /a.sfc") }) {
		t.Fatalf("the file was not read back: %q", link.logged())
	}
}

func TestDamagedFileIsReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func([]byte) []byte
		want   string
	}{
		{"changed", func(p []byte) []byte { p[1234] ^= 0x40; return p }, "differs from the one sent"},
		{"short", func(p []byte) []byte { return p[:len(p)-1000] }, "has 69000 bytes instead of 70000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := captureNotifications(t)
			link, _, dev := testDevice(t)
			setDamage(link, tc.damage)
			data := pattern(70_000)
			_, err := dev.PutFile(context.Background(), "/games/zelda.sfc", uint32(len(data)), bytes.NewReader(data), nil)
			var damaged *damagedFileError
			if !errors.As(err, &damaged) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PutFile() = %v, want %q", err, tc.want)
			}
			got := n.waitFor(t, "The file on the card is damaged", time.Second)
			if !strings.Contains(got, "zelda.sfc did not reach the card intact. Send it again.") {
				t.Fatalf("notification %q", got)
			}

			// the device still works afterwards:
			setDamage(link, nil)
			if _, err := dev.PutFile(context.Background(), "/games/zelda.sfc", uint32(len(data)), bytes.NewReader(data), nil); err != nil {
				t.Fatalf("PutFile() again = %v", err)
			}
		})
	}
}

func TestFileCheckCanBeTurnedOff(t *testing.T) {
	verifyFiles = false
	t.Cleanup(func() { verifyFiles = true })
	link, _, dev := testDevice(t)
	setDamage(link, func(p []byte) []byte { p[0] ^= 1; return p })
	data := pattern(5000)
	if _, err := dev.PutFile(context.Background(), "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil); err != nil {
		t.Fatalf("PutFile() = %v", err)
	}
	for _, l := range link.logged() {
		if strings.HasPrefix(l, "GetFile") {
			t.Fatalf("the file was read back although checks are off: %q", link.logged())
		}
	}
}

func TestOldLinkIsReportedOnce(t *testing.T) {
	n := captureNotifications(t)
	versionsMu.Lock()
	clear(versions)
	versionsMu.Unlock()

	link, _, dev := testDevice(t)
	link.mu.Lock()
	link.appVersion = "sd2snes-link 1.0.0"
	link.mu.Unlock()
	if _, err := dev.ReadDirectory(context.Background(), "/"); err != nil {
		t.Fatal(err)
	}
	got := n.waitFor(t, "Please update the Link", time.Second)
	if !strings.Contains(got, "runs version 1.0.0. Version 1.1.0 or newer is recommended") {
		t.Fatalf("notification %q", got)
	}

	// a new connection to the same Link says nothing more:
	link.dropAll()
	notifyMu.Lock()
	clear(lastNotified)
	notifyMu.Unlock()
	if _, err := dev.ReadDirectory(context.Background(), "/"); err != nil {
		t.Fatal(err)
	}
	if len(n.all()) != 1 {
		t.Fatalf("notifications %q", n.all())
	}
}

func TestRecentLinkIsNotReported(t *testing.T) {
	n := captureNotifications(t)
	versionsMu.Lock()
	clear(versions)
	versionsMu.Unlock()
	_, _, dev := testDevice(t) // the fake Link runs 1.1.0b18
	if _, err := dev.ReadDirectory(context.Background(), "/"); err != nil {
		t.Fatal(err)
	}
	if got := n.all(); len(got) != 0 {
		t.Fatalf("notifications %q", got)
	}
}

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		in    string
		want  [3]int
		ok    bool
		older bool
	}{
		{"sd2snes-link 1.1.0b18", [3]int{1, 1, 0}, true, false},
		{"sd2snes-link 1.0.0", [3]int{1, 0, 0}, true, true},
		{"sd2snes-link 1.0.9b3", [3]int{1, 0, 9}, true, true},
		{"sd2snes-link 2.0.0", [3]int{2, 0, 0}, true, false},
		{"QUsb2Snes-0.7.25", [3]int{}, false, false},
		{"sd2snes-link beta", [3]int{}, false, false},
		{"", [3]int{}, false, false},
	} {
		v, ok := parseVersion(tc.in)
		if v != tc.want || ok != tc.ok || (ok && older(v, recommendedVersion) != tc.older) {
			t.Errorf("parseVersion(%q) = %v, %v", tc.in, v, ok)
		}
	}
}
