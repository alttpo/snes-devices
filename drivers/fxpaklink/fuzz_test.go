package fxpaklink

import (
	"net"
	"strings"
	"testing"
	"unicode/utf8"
)

// The parsers read what people type and what a network sends: none may panic, whatever it is.

func FuzzParseHosts(f *testing.F) {
	for _, s := range []string{"", "sd2snes.local", "a:1,b:2", " ws://x:1/ ", "[::1]:23074", "::1", ",,,", "host:", ":80", "a,a,a"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, list string) {
		seen := map[string]bool{}
		for _, h := range parseHosts(list) {
			if seen[h] {
				t.Fatalf("%q twice in %q", h, list)
			}
			seen[h] = true
			if _, _, err := net.SplitHostPort(h); err != nil {
				t.Fatalf("host %q from %q has no port: %v", h, list, err)
			}
		}
	})
}

func FuzzParseVersion(f *testing.F) {
	for _, s := range []string{"", "sd2snes-link 1.1.0b21", "SNI-v0.0.99", "sd2snes-link", "sd2snes-link x.y.z", "sd2snes-link 99999999999999999999.1.1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, version string) {
		_, _ = parseVersion(version)
		_ = versionNumber(version)
		noteLinkVersion("fuzz:1", version)
	})
}

func FuzzAddressOf(f *testing.F) {
	f.Add([]byte{}, "x.local.")
	f.Add([]byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 'x', 5, 'l', 'o', 'c', 'a', 'l', 0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 1, 2, 3, 4}, "x.local.")
	f.Fuzz(func(t *testing.T, packet []byte, name string) {
		if ip := addressOf(packet, name); ip != nil && ip.To4() == nil {
			t.Fatalf("not an IPv4 address: %v", ip)
		}
	})
}

func FuzzParseFileSize(f *testing.F) {
	for _, s := range []string{"", "10", "ffffffff", "100000000", "-1", "0x10", "zz"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if n, err := parseFileSize([]string{s}); err == nil && strings.TrimLeft(s, "0") == "" && n != 0 {
			t.Fatalf("%q gave %d", s, n)
		}
		_, _ = parseFileSize(nil)
	})
}

func FuzzClip(f *testing.F) {
	f.Add("hello", 3)
	f.Add("héllo wörld", 5)
	f.Add("", 1)
	f.Fuzz(func(t *testing.T, s string, max int) {
		if max < 1 || max > 1000 || !utf8.ValidString(s) {
			return
		}
		if got := clip(s, max); utf8.RuneCountInString(got) > max {
			t.Fatalf("clip(%q, %d) = %q is longer", s, max, got)
		}
	})
}
