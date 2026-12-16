package fxpakpro

import (
	"context"
	"testing"

	"github.com/alttpo/snes-devices/protos/sni"
)

// TestDevice_mkdir makes nested folders in a test folder of its own, checks
// that they are listed as folders, and that making one again fails.
func TestDevice_mkdir(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	dir := newTestDir(t, d, "mkdir")

	for _, p := range []string{dir + "/a", dir + "/a/sub", dir + "/b"} {
		if err := d.mkdir(ctx, p); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	for path, want := range map[string][]string{dir: {"a", "b"}, dir + "/a": {"sub"}, dir + "/a/sub": nil} {
		got := listing(t, d, path)
		if len(got) != len(want) {
			t.Errorf("ls %s: %d entries, want %v", path, len(got), want)
		}
		for _, name := range want {
			if e, ok := got[name]; !ok || e.Type != sni.DirEntryType_Directory {
				t.Errorf("ls %s: %q is %+v, want a folder", path, name, e)
			}
		}
	}
	if err := d.mkdir(ctx, dir+"/a"); err == nil {
		t.Errorf("mkdir of an existing folder succeeded")
	}
	if err := d.mkdir(ctx, dir+"/missing/sub"); err == nil {
		t.Errorf("mkdir in a missing folder succeeded")
	}
	if _, _, _, err := d.info(ctx); err != nil {
		t.Fatalf("info after the failed mkdirs: %v", err)
	}
}
