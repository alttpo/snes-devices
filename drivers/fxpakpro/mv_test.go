package fxpakpro

import (
	"context"
	"testing"
)

// TestDevice_mv renames a file it uploads into a test folder of its own and
// checks that the contents moved with the name; renaming onto an existing
// file must fail and leave both files as they were.
func TestDevice_mv(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	r := testRand(t)
	dir := newTestDir(t, d, "mv")

	data := randBytes(r, 1+r.IntN(5000))
	other := randBytes(r, 1+r.IntN(5000))
	putChecked(t, d, dir+"/test1", data)
	putChecked(t, d, dir+"/other", other)

	if err := d.mv(ctx, dir+"/test1", "test2"); err != nil {
		t.Fatalf("mv test1 test2: %v", err)
	}
	got := listing(t, d, dir)
	if _, ok := got["test1"]; ok {
		t.Errorf("test1 is still listed")
	}
	if _, ok := got["test2"]; !ok {
		t.Fatalf("test2 is not listed: %v", got)
	}
	checkFile(t, d, dir+"/test2", data)

	if err := d.mv(ctx, dir+"/test2", "other"); err == nil {
		t.Errorf("mv onto an existing file succeeded")
	}
	checkFile(t, d, dir+"/test2", data)
	checkFile(t, d, dir+"/other", other)
}
