package fxpakpro

import (
	"context"
	"fmt"
	"path"
	"testing"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

// TestDevice_listFiles builds a tree of its own (files of PRNG sizes and
// names, and folders, enough entries to need several LS blocks) in a test
// folder, and checks that LS lists exactly what is there: names, types and, on
// firmware v1.12.0 and later, sizes and attributes. The root, by "/" and "",
// must list the test folder; a missing folder must fail.
func TestDevice_listFiles(t *testing.T) {
	d := openExactDevice(t)
	t.Cleanup(func() { d.Close() }) // after the test folder is removed
	ctx := context.Background()
	r := testRand(t)
	dir := newTestDir(t, d, "ls")

	type entry struct {
		dir  bool
		size int
	}
	want := map[string]map[string]entry{dir: {}, dir + "/sub": {}}
	if err := d.mkdir(ctx, dir+"/sub"); err != nil {
		t.Fatal(err)
	}
	want[dir]["sub"] = entry{dir: true}
	// long names fill the 512-byte LS blocks quickly
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789 _-"
	for i := 0; i < 24; i++ {
		folder := dir
		if i%4 == 3 {
			folder = dir + "/sub"
		}
		name := make([]byte, 1+r.IntN(60))
		for j := range name {
			name[j] = letters[r.IntN(len(letters))]
		}
		n := fmt.Sprintf("%02d %s.bin", i, name)
		size := r.IntN(3000)
		if size == 0 {
			size = 1
		}
		putChecked(t, d, folder+"/"+n, randBytes(r, size))
		want[folder][n] = entry{size: size}
	}

	check := func(folder string, got []devices.DirEntry) {
		t.Helper()
		seen := map[string]bool{}
		for _, f := range got {
			if f.Name == "." || f.Name == ".." {
				continue
			}
			w, ok := want[folder][f.Name]
			if !ok {
				t.Errorf("ls %s: unexpected %q", folder, f.Name)
				continue
			}
			seen[f.Name] = true
			if (f.Type == sni.DirEntryType_Directory) != w.dir {
				t.Errorf("ls %s: %q has type %v", folder, f.Name, f.Type)
			}
			if d.ext.lsFlags != lsFlagsAll {
				if f.Size != nil || f.FatDate != nil || f.FatTime != nil || f.FatAttributes != nil {
					t.Errorf("ls %s: %q has file info from firmware without LS flags: %+v", folder, f.Name, f)
				}
				continue
			}
			// firmware v1.12.0 and later: every entry has the file info
			if f.Size == nil || f.FatDate == nil || f.FatTime == nil || f.FatAttributes == nil {
				t.Fatalf("ls %s: %q: file info missing: %+v", folder, f.Name, f)
			}
			if (*f.FatAttributes&0x10 != 0) != w.dir {
				t.Errorf("ls %s: %q: attributes $%02x", folder, f.Name, *f.FatAttributes)
			}
			if !w.dir && *f.Size != uint32(w.size) {
				t.Errorf("ls %s: %q: size %d, want %d", folder, f.Name, *f.Size, w.size)
			}
		}
		for n := range want[folder] {
			if !seen[n] {
				t.Errorf("ls %s: %q missing", folder, n)
			}
		}
	}
	for folder := range want {
		got, err := d.listFiles(ctx, folder)
		if err != nil {
			t.Fatalf("ls %s: %v", folder, err)
		}
		check(folder, got)
		// again without the leading slash
		if got, err = d.listFiles(ctx, folder[1:]); err != nil {
			t.Fatalf("ls %s: %v", folder[1:], err)
		}
		check(folder, got)
	}

	for _, root := range []string{"/", ""} {
		got, err := d.listFiles(ctx, root)
		if err != nil {
			t.Fatalf("ls %q: %v", root, err)
		}
		found := false
		for _, f := range got {
			found = found || f.Name == path.Base(dir) && f.Type == sni.DirEntryType_Directory
		}
		if !found {
			t.Errorf("ls %q does not list %s", root, dir)
		}
	}

	if _, err := d.listFiles(ctx, dir+"/missing"); err == nil {
		t.Errorf("ls of a missing folder succeeded")
	}
	if _, _, _, err := d.info(ctx); err != nil {
		t.Fatalf("info after the failed ls: %v", err)
	}
}
