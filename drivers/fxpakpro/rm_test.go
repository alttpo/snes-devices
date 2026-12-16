package fxpakpro

import (
	"context"
	"testing"
)

// TestDevice_rm removes files and folders from a tree it builds in a test
// folder of its own: a folder that is not empty and a missing file must not
// be removed, everything else must go.
func TestDevice_rm(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	r := testRand(t)
	dir := newTestDir(t, d, "rm")

	for _, p := range []string{dir + "/sub", dir + "/sub/deeper"} {
		if err := d.mkdir(ctx, p); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	putChecked(t, d, dir+"/sub/a.bin", randBytes(r, 1+r.IntN(2000)))
	putChecked(t, d, dir+"/b.bin", randBytes(r, 1+r.IntN(2000)))

	if err := d.rm(ctx, dir+"/sub"); err == nil {
		t.Fatalf("rm of a folder that is not empty succeeded")
	}
	if err := d.rm(ctx, dir+"/nope.bin"); err == nil {
		t.Fatalf("rm of a missing file succeeded")
	}
	for _, p := range []string{dir + "/sub/a.bin", dir + "/sub/deeper", dir + "/sub", dir + "/b.bin"} {
		if err := d.rm(ctx, p); err != nil {
			t.Fatalf("rm %s: %v", p, err)
		}
	}
	if got := listing(t, d, dir); len(got) != 0 {
		t.Fatalf("ls %s after removing everything: %v", dir, got)
	}
}
