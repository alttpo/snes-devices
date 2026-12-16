package fxpakpro

// Helpers that keep the hardware tests independent of whatever is on the SD
// card: each test works in a folder of its own, made fresh in the card's root
// and removed with everything in it when the test ends, and makes its data
// itself, with a PRNG whose seed is logged so that a failure can be replayed.

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

// cardFS is the part of a device the folder helpers need: *Device and the
// AutoCloseableDevice wrapper both have it.
type cardFS interface {
	MakeDirectory(ctx context.Context, path string) error
	ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error)
	RemoveFile(ctx context.Context, path string) error
}

// testSeed is the PRNG seed for this run: SNES_DEVICES_TEST_SEED if set, else
// the clock. Tests log it; set it to replay a failure with the same data.
var testSeed = func() uint64 {
	if v := os.Getenv("SNES_DEVICES_TEST_SEED"); v != "" {
		if n, err := strconv.ParseUint(v, 0, 64); err == nil {
			return n
		}
	}
	return uint64(time.Now().UnixNano())
}()

// testRand returns a PRNG for t, seeded from testSeed and the test's name so
// that each test gets its own stream.
func testRand(t testing.TB) *rand.Rand {
	t.Helper()
	var h uint64 = 14695981039346656037
	for _, c := range []byte(t.Name()) {
		h = (h ^ uint64(c)) * 1099511628211
	}
	t.Logf("PRNG seed %d (replay with SNES_DEVICES_TEST_SEED=%d)", testSeed, testSeed)
	return rand.New(rand.NewPCG(testSeed, h))
}

// randBytes returns n bytes from r.
func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := 0; i < n; i += 8 {
		var w [8]byte
		binary.LittleEndian.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}
	return b
}

// newTestDir makes a folder of its own for t in the card's root, named
// /sdtest-<name>-<random>, and removes it, with everything in it, when t ends.
// It fails t if the folder is already there (so the name is never shared with
// anything else) or cannot be made.
func newTestDir(t testing.TB, fs cardFS, name string) string {
	t.Helper()
	ctx := context.Background()
	dir := fmt.Sprintf("/sdtest-%s-%08x", name, rand.Uint32())
	if _, err := fs.ReadDirectory(ctx, dir); err == nil {
		t.Fatalf("%s already exists", dir)
	}
	if err := fs.MakeDirectory(ctx, dir); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	t.Logf("test folder %s", dir)
	t.Cleanup(func() {
		if err := removeTree(context.Background(), fs, dir); err != nil {
			t.Errorf("cleanup of %s: %v", dir, err)
		}
	})
	return dir
}

// removeTree removes path and, if it is a folder, everything in it.
func removeTree(ctx context.Context, fs cardFS, path string) error {
	ents, err := fs.ReadDirectory(ctx, path)
	if err == nil {
		for _, e := range ents {
			if e.Name == "." || e.Name == ".." {
				continue
			}
			child := path + "/" + e.Name
			if e.Type == sni.DirEntryType_Directory {
				err = removeTree(ctx, fs, child)
			} else {
				err = fs.RemoveFile(ctx, child)
			}
			if err != nil {
				return fmt.Errorf("rm %s: %w", child, err)
			}
		}
	}
	if err = fs.RemoveFile(ctx, path); err != nil {
		return fmt.Errorf("rm %s: %w", path, err)
	}
	return nil
}

// listing returns path's entries by name, without "." and "..".
func listing(t testing.TB, fs cardFS, path string) map[string]devices.DirEntry {
	t.Helper()
	ents, err := fs.ReadDirectory(context.Background(), path)
	if err != nil {
		t.Fatalf("ls %s: %v", path, err)
	}
	m := make(map[string]devices.DirEntry, len(ents))
	for _, e := range ents {
		if e.Name != "." && e.Name != ".." {
			m[e.Name] = e
		}
	}
	return m
}

// putChecked uploads data to path and reads it back, failing t unless the card
// holds exactly data.
func putChecked(t testing.TB, d *Device, path string, data []byte) {
	t.Helper()
	ctx := context.Background()
	if _, err := d.putFile(ctx, path, uint32(len(data)), bytes.NewReader(data), nil); err != nil {
		t.Fatalf("put %s (%d bytes): %v", path, len(data), err)
	}
	checkFile(t, d, path, data)
}

// checkFile fails t unless the file at path holds exactly data.
func checkFile(t testing.TB, d *Device, path string, data []byte) {
	t.Helper()
	var w bytes.Buffer
	n, err := d.getFile(context.Background(), path, &w, nil, nil)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	if n != uint32(len(data)) || !bytes.Equal(w.Bytes(), data) {
		t.Fatalf("get %s: %d bytes; %s", path, n, describeMismatch(w.Bytes(), data))
	}
}
