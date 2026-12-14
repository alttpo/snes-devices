// Package remexpath implements the path rules of the Remex filesystem opcodes
// (sd2snes src/REMEX.md, section 10.3): absolute UTF-8 paths whose characters
// code page 1252 can represent, with FAT's restrictions on names, and FAT's
// case-insensitive matching.
//
// The test vectors in testdata/paths.json are meant to be shared with the
// firmware and emulator implementations of the same rules.
package remexpath

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxComponent is the longest path component, in characters.
const MaxComponent = 255

// ErrBadPath is wrapped by every error Check returns.
var ErrBadPath = errors.New("bad path")

// cp1252High maps code page 1252 bytes $80-$9F to Unicode. Zero marks the
// five bytes the code page leaves undefined.
var cp1252High = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

var cp1252FromRune = func() map[rune]byte {
	m := make(map[rune]byte, 27)
	for i, r := range cp1252High {
		if r != 0 {
			m[r] = byte(0x80 + i)
		}
	}
	return m
}()

// ToCP1252 returns the code page 1252 byte for r, if there is one. Control
// characters U+0080-U+009F have none: those bytes hold other characters.
func ToCP1252(r rune) (byte, bool) {
	switch {
	case r < 0x80:
		return byte(r), true
	case r >= 0xA0 && r <= 0xFF:
		return byte(r), true
	}
	b, ok := cp1252FromRune[r]
	return b, ok
}

// FromCP1252 returns the character for code page 1252 byte b, and false for
// the five undefined bytes.
func FromCP1252(b byte) (rune, bool) {
	if b >= 0x80 && b <= 0x9F {
		r := cp1252High[b-0x80]
		return r, r != 0
	}
	return rune(b), true
}

// Fold maps r to the form FAT compares names in under code page 1252: upper
// case, as FatFs's ExCvt table for that code page does.
func Fold(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z':
		return r - 0x20
	case r >= 0xE0 && r <= 0xFE && r != 0xF7:
		return r - 0x20
	case r == 0xFF:
		return 0x178
	case r == 0x161, r == 0x153, r == 0x17E:
		return r - 1
	}
	return r
}

// EqualFold reports whether two names are the same on FAT.
func EqualFold(a, b string) bool {
	for a != "" && b != "" {
		ra, na := utf8.DecodeRuneInString(a)
		rb, nb := utf8.DecodeRuneInString(b)
		if Fold(ra) != Fold(rb) {
			return false
		}
		a, b = a[na:], b[nb:]
	}
	return a == b
}

// Key returns a string that is equal for names that EqualFold matches.
func Key(name string) string {
	var sb strings.Builder
	for _, r := range name {
		sb.WriteRune(Fold(r))
	}
	return sb.String()
}

// HasPrefixFold reports whether path is prefix or inside the folder prefix,
// matching case-insensitively.
func HasPrefixFold(path, prefix string) bool {
	if prefix == "/" {
		return true
	}
	// Fold keeps each character's UTF-8 length, so names that match have the
	// same length in bytes.
	if len(path) < len(prefix) || !EqualFold(path[:len(prefix)], prefix) {
		return false
	}
	return len(path) == len(prefix) || path[len(prefix)] == '/'
}

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadPath, fmt.Sprintf(format, a...))
}

// Check checks path against the rules of section 10.3 and returns its
// components ("/" has none). maxPath is the device's max_path, the longest
// path in code page 1252 bytes.
func Check(path string, maxPath int) ([]string, error) {
	if path == "" || path[0] != '/' {
		return nil, bad("%q is not absolute", path)
	}
	if path == "/" {
		return nil, nil
	}
	if strings.HasSuffix(path, "/") {
		return nil, bad("%q ends with /", path)
	}
	// every character is one CP1252 byte, so the CP1252 length is the
	// character count
	if n := utf8.RuneCountInString(path); n > maxPath {
		return nil, bad("%q is %d characters long; the longest allowed is %d", path, n, maxPath)
	}
	comps := strings.Split(path[1:], "/")
	for _, c := range comps {
		if err := CheckName(c); err != nil {
			return nil, err
		}
	}
	return comps, nil
}

// CheckName checks one path component.
func CheckName(c string) error {
	if c == "" {
		return bad("empty path component")
	}
	if c == "." || c == ".." {
		return bad("path component %q", c)
	}
	if last := c[len(c)-1]; last == ' ' || last == '.' {
		return bad("path component %q ends with a space or a dot", c)
	}
	n := 0
	for i := 0; i < len(c); {
		r, size := utf8.DecodeRuneInString(c[i:])
		if r == utf8.RuneError && size <= 1 {
			return bad("invalid UTF-8 at byte %d of %q", i, c)
		}
		i += size
		n++
		switch {
		case r < 0x20, r == 0x7F:
			return bad("control character U+%04X in %q", r, c)
		case strings.ContainsRune(`"*:<>?\|`, r):
			return bad("character %q is not allowed in %q", r, c)
		}
		if _, ok := ToCP1252(r); !ok {
			return bad("character U+%04X in %q is not in code page 1252", r, c)
		}
	}
	if n > MaxComponent {
		return bad("path component of %d characters; the longest allowed is %d", n, MaxComponent)
	}
	return nil
}

// Join returns the path of name in folder dir.
func Join(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// Split returns the folder and the last component of a valid path other than
// "/".
func Split(path string) (dir, name string) {
	i := strings.LastIndexByte(path, '/')
	dir, name = path[:i], path[i+1:]
	if dir == "" {
		dir = "/"
	}
	return
}
