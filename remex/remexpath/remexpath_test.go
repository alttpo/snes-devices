package remexpath

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

type vector struct {
	Path    *string `json:"path"`
	Hex     string  `json:"hex"`
	Valid   bool    `json:"valid"`
	Root    bool    `json:"root"`
	MaxPath int     `json:"max_path"`
	Why     string  `json:"why"`
}

func TestVectors(t *testing.T) {
	b, err := os.ReadFile("testdata/paths.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Vectors []vector }
	if err = json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) < 40 {
		t.Fatalf("only %d vectors", len(f.Vectors))
	}
	for _, v := range f.Vectors {
		var p string
		if v.Path != nil {
			p = *v.Path
		} else {
			raw, err := hex.DecodeString(v.Hex)
			if err != nil {
				t.Fatal(err)
			}
			p = string(raw)
		}
		maxPath := 255
		if v.MaxPath != 0 {
			maxPath = v.MaxPath
		}
		comps, err := Check(p, maxPath)
		if v.Valid != (err == nil) {
			t.Errorf("Check(%q) = %v; want valid %v (%s)", p, err, v.Valid, v.Why)
		}
		if err != nil && !errors.Is(err, ErrBadPath) {
			t.Errorf("Check(%q) error %v does not wrap ErrBadPath", p, err)
		}
		if v.Valid && (len(comps) == 0) != v.Root {
			t.Errorf("Check(%q) gave %d components", p, len(comps))
		}
	}
	if _, err := Check("/"+strings.Repeat("é", 255), 255); err == nil {
		t.Errorf("a path of 256 characters was accepted")
	}
}

func TestCP1252(t *testing.T) {
	n := 0
	for b := 0; b < 256; b++ {
		r, ok := FromCP1252(byte(b))
		if !ok {
			continue
		}
		n++
		back, ok := ToCP1252(r)
		if !ok || back != byte(b) {
			t.Errorf("byte $%02X -> U+%04X -> $%02X %v", b, r, back, ok)
		}
	}
	if n != 251 {
		t.Errorf("%d defined bytes; want 251", n)
	}
	for _, r := range []rune{0x80, 0x9F, 0x100, 0x2000, 0xFFFD} {
		if _, ok := ToCP1252(r); ok {
			t.Errorf("U+%04X is not in CP1252", r)
		}
	}
}

func TestFold(t *testing.T) {
	for _, c := range []struct {
		a, b string
		eq   bool
	}{
		{"Zelda.SFC", "zelda.sfc", true},
		{"POKÉMON", "pokémon", true},
		{"ÿ", "Ÿ", true},
		{"œš", "ŒŠ", true},
		{"ß", "SS", false},
		{"a", "ab", false},
		{"é", "e", false},
	} {
		if got := EqualFold(c.a, c.b); got != c.eq {
			t.Errorf("EqualFold(%q, %q) = %v", c.a, c.b, got)
		}
		if got := Key(c.a) == Key(c.b); got != c.eq {
			t.Errorf("Key(%q) == Key(%q) is %v", c.a, c.b, got)
		}
	}
}

func TestHasPrefixFold(t *testing.T) {
	for _, c := range []struct {
		path, prefix string
		want         bool
	}{
		{"/a/b", "/A", true},
		{"/a", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
		{"/x", "/", true},
	} {
		if got := HasPrefixFold(c.path, c.prefix); got != c.want {
			t.Errorf("HasPrefixFold(%q, %q) = %v", c.path, c.prefix, got)
		}
	}
}

func TestSplitJoin(t *testing.T) {
	for _, p := range []string{"/a", "/a/b", "/a/b/c.txt"} {
		d, n := Split(p)
		if Join(d, n) != p {
			t.Errorf("Split(%q) = %q, %q", p, d, n)
		}
	}
}
