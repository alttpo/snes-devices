package fxpakpro

import (
	"bytes"
	"context"
	"fmt"
	"testing"
)

// DoNotTestDevice_getFile_bug uploads an empty file twice and reads it back:
// disabled, since an empty file has been seen to upset the firmware's GET.
func DoNotTestDevice_getFile_bug(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	path := newTestDir(t, d, "getempty") + "/empty.sfc"

	for i := 0; i < 2; i++ {
		if _, err := d.PutFile(ctx, path, 0, bytes.NewReader(nil), nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		var w bytes.Buffer
		n, err := d.getFile(ctx, path, &w, nil, nil)
		if err != nil || n != 0 || w.Len() != 0 {
			t.Fatalf("[%d] getFile: %d bytes, %d written, %v", i, n, w.Len(), err)
		}
	}
}

// TestDevice_getFile_oddSizes uploads files of sizes around the 512-byte block
// and odd sizes, filled from the PRNG, and reads each back.
func TestDevice_getFile_oddSizes(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	r := testRand(t)
	dir := newTestDir(t, d, "getfile")

	sizes := []int{1, 63, 64, 65, 511, 512, 513, 1023, 1024*17 + 599, 1 + r.IntN(70000)}
	files := make([][]byte, len(sizes))
	for i, size := range sizes {
		files[i] = randBytes(r, size)
		if _, err := d.PutFile(ctx, fmt.Sprintf("%s/test%d.sfc", dir, i), uint32(size), bytes.NewReader(files[i]), nil); err != nil {
			t.Fatalf("put %d bytes: %v", size, err)
		}
	}
	for i, size := range sizes {
		t.Run(fmt.Sprintf("%d", size), func(t *testing.T) {
			checkFile(t, d, fmt.Sprintf("%s/test%d.sfc", dir, i), files[i])
		})
	}
}
