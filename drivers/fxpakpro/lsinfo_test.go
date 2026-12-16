package fxpakpro

// LS with firmware v1.12.0's file-info flags, against fxpaksim.

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/drivers/fxpakpro/fxpaksim"
	"github.com/alttpo/snes-devices/protos/sni"
)

var lsInfoCaps = []sni.DeviceCapability{
	sni.DeviceCapability_ReadDirectoryFileSize,
	sni.DeviceCapability_ReadDirectoryFileDate,
	sni.DeviceCapability_ReadDirectoryFileTime,
	sni.DeviceCapability_ReadDirectoryFileAttributes,
}

// newSimVersion opens a device on a simulator that reports version and, if
// fileInfo, honours LS byte 7.
func newSimVersion(t *testing.T, version string, fileInfo bool) (*fxpaksim.Device, *Device) {
	t.Helper()
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.Version, sim.LSFileInfo = version, fileInfo
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return sim, d
}

// lsFixture writes files whose names fill several LS blocks and returns the
// sizes by name.
func lsFixture(t *testing.T, sim *fxpaksim.Device) map[string]int {
	t.Helper()
	sizes := map[string]int{}
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("f%02d-%s.bin", i, strings.Repeat("x", i%40))
		data := bytes.Repeat([]byte{byte(i)}, 70000*(i%3)+i)
		if err := sim.WriteFile("/dir/"+name, data); err != nil {
			t.Fatal(err)
		}
		sizes[name] = len(data)
	}
	if err := sim.WriteFile("/dir/sub/inner.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	sizes["sub"] = 0
	return sizes
}

func TestLS_fileInfo(t *testing.T) {
	sim, d := newSimVersion(t, "1.12.0", true)
	ctx := ctxT(t)
	sizes := lsFixture(t, sim)

	caps := capabilitiesFor(d.ext, true)
	for _, c := range lsInfoCaps {
		if !slices.Contains(caps, c) {
			t.Errorf("capabilities lack %v", c)
		}
	}

	files, err := d.ReadDirectory(ctx, "/dir")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(sizes) {
		t.Fatalf("%d entries, want %d", len(files), len(sizes))
	}
	for _, f := range files {
		size, ok := sizes[f.Name]
		if !ok {
			t.Fatalf("unexpected entry %q", f.Name)
		}
		if f.Size == nil || f.FatDate == nil || f.FatTime == nil || f.FatAttributes == nil {
			t.Fatalf("%q: missing fields: %+v", f.Name, f)
		}
		if *f.Size != uint32(size) {
			t.Errorf("%q: size %d, want %d", f.Name, *f.Size, size)
		}
		fdate, ftime, attr, _ := sim.Stat("/dir/" + f.Name)
		if *f.FatDate != uint32(fdate) || *f.FatTime != uint32(ftime) || *f.FatAttributes != uint32(attr) {
			t.Errorf("%q: date/time/attr %04x/%04x/%02x, want %04x/%04x/%02x",
				f.Name, *f.FatDate, *f.FatTime, *f.FatAttributes, fdate, ftime, attr)
		}
		wantType := sni.DirEntryType_File
		if f.Name == "sub" {
			wantType = sni.DirEntryType_Directory
		}
		if f.Type != wantType {
			t.Errorf("%q: type %v, want %v", f.Name, f.Type, wantType)
		}
	}

	// the fields survive the trip through gRPC's message
	p := devices.DirEntryFromProto(files[0].Proto())
	if *p.Size != *files[0].Size || *p.FatDate != *files[0].FatDate ||
		*p.FatTime != *files[0].FatTime || *p.FatAttributes != *files[0].FatAttributes {
		t.Errorf("proto round trip: %+v, want %+v", p, files[0])
	}

	// a failed listing keeps the stream aligned
	if _, err = d.ReadDirectory(ctx, "/missing"); err == nil {
		t.Fatal("listing a missing folder succeeded")
	}
	if files, err = d.ReadDirectory(ctx, "/dir/sub"); err != nil || len(files) != 1 || *files[0].Size != 1 {
		t.Fatalf("after a failed listing: %+v, %v", files, err)
	}
}

// Older firmware ignores byte 7: the driver must not ask, nor report the
// capabilities.
func TestLS_olderFirmware(t *testing.T) {
	for _, version := range []string{"", "1.11.2", "SNAPSHOT"} {
		t.Run(version, func(t *testing.T) {
			// a simulator that would honour byte 7 shows whether the driver
			// sent it
			sim, d := newSimVersion(t, version, true)
			sizes := lsFixture(t, sim)

			caps := capabilitiesFor(d.ext, true)
			for _, c := range lsInfoCaps {
				if slices.Contains(caps, c) {
					t.Errorf("capabilities have %v", c)
				}
			}
			files, err := d.ReadDirectory(ctxT(t), "/dir")
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != len(sizes) {
				t.Fatalf("%d entries, want %d", len(files), len(sizes))
			}
			for _, f := range files {
				if _, ok := sizes[f.Name]; !ok {
					t.Fatalf("unexpected entry %q", f.Name)
				}
				if f.Size != nil || f.FatDate != nil || f.FatTime != nil || f.FatAttributes != nil {
					t.Fatalf("%q: fields set: %+v", f.Name, f)
				}
			}
		})
	}
}

func TestLS_flagsForVersion(t *testing.T) {
	for v, want := range map[string]uint8{
		"1.12.0":               lsFlagsAll,
		"v1.12.0":              lsFlagsAll,
		"1.12.0-next-abcdef":   lsFlagsAll,
		"v1.12-next":           lsFlagsAll,
		"1.13":                 lsFlagsAll,
		"2.0.0":                lsFlagsAll,
		"1.11.2":               0,
		"v1.11.2-next-24ae854": 0,
		"1.2.0":                0,
		"0.99":                 0,
		"SNAPSHOT":             0,
		"20261216120000":       0,
		"snes9x 1.62":          0,
		"1.11.2-sim":           0,
		"":                     0,
	} {
		if got := lsFlagsForVersion(v); got != want {
			t.Errorf("lsFlagsForVersion(%q) = %x, want %x", v, got, want)
		}
	}
}
