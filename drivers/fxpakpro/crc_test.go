package fxpakpro

// FileCRC32 against fxpaksim: batches of paths, resuming across commands,
// sd2snes+'s key mode and its busy answer.

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/drivers/fxpakpro/fxpaksim"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

func TestCRC_batch(t *testing.T) {
	sim, d := newSim(t)
	ctx := ctxT(t)

	// more files than one command takes, some larger than its budget, and
	// paths long enough that fewer than 16 fit
	var files []devices.FileCRC32File
	var want [][]byte
	for i := 0; i < 40; i++ {
		data := bytes.Repeat([]byte{byte(i), byte(i * 3)}, 1000*(i%5)+i+50)
		if i%7 == 3 {
			data = bytes.Repeat([]byte{byte(i)}, fxpaksim.CRCBudget*2+i)
		}
		p := fmt.Sprintf("/f%02d-%s.bin", i, strings.Repeat("x", (i%4)*15))
		if err := sim.WriteFile(p, data); err != nil {
			t.Fatal(err)
		}
		f := devices.FileCRC32File{Path: p}
		if i%10 == 5 {
			// a range: it starts its own command
			f.Offset, f.Length = 7, uint32(len(data)-20)
			data = data[7 : len(data)-13]
		}
		files = append(files, f)
		want = append(want, data)
	}
	if err := d.MakeDirectory(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	files = append(files, devices.FileCRC32File{Path: "/missing"}, devices.FileCRC32File{Path: "/dir"},
		devices.FileCRC32File{Path: "relative.bin"}, devices.FileCRC32File{Path: files[0].Path, Offset: 1 << 20})
	want = append(want, nil, nil, nil, nil)

	res, err := d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != len(files) {
		t.Fatalf("%d results for %d files", len(res), len(files))
	}
	for i, r := range res {
		switch {
		case i < 40:
			if r.Status != sni.FileCRC32Status_FileCRC32StatusOK || r.Offset != files[i].Offset ||
				r.Length != uint32(len(want[i])) || r.CRC32 != crc32.ChecksumIEEE(want[i]) {
				t.Fatalf("%d %s: %+v", i, files[i].Path, r)
			}
		case i < 43:
			if r.Status != sni.FileCRC32Status_FileCRC32StatusNotFound {
				t.Fatalf("%d %s: %+v", i, files[i].Path, r)
			}
		default:
			if r.Status != sni.FileCRC32Status_FileCRC32StatusReadError {
				t.Fatalf("%d %s: %+v", i, files[i].Path, r)
			}
		}
	}

	for _, f := range []devices.FileCRC32File{{Path: ""}, {Path: "/a\x00b"}, {Path: "/" + strings.Repeat("a", 255)}} {
		_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, []devices.FileCRC32File{f})
		wantCode(t, err, codes.InvalidArgument)
	}
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode(7), files[:1])
	wantCode(t, err, codes.InvalidArgument)
	// this firmware has no key mode
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeKey, files[:1])
	wantCode(t, err, codes.Unimplemented)
	if res, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, nil); err != nil || len(res) != 0 {
		t.Fatalf("%v %v", res, err)
	}
}

// sd2snes+'s quick keys: CRC and key mode, no length.
func TestCRC_key(t *testing.T) {
	sim, err := fxpaksim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.ExtInfoOnly = []byte{0x01, 1, byte(extCapCRC | extCapCRCKey | extCapFileOff)}
	sim.CRCKeyMode = true
	d, err := openTCPDevice(sim.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := ctxT(t)

	big := make([]byte, 293*1024+512)
	for i := range big {
		big[i] = byte(i*11 + i>>9)
	}
	nes := append([]byte("NES\x1a"), make([]byte, 40_000)...)
	small := []byte("small rom")
	for p, data := range map[string][]byte{"/big.sfc": big, "/a.nes": nes, "/small.sfc": small} {
		if err = sim.WriteFile(p, data); err != nil {
			t.Fatal(err)
		}
	}
	body := big[512:]
	keyBig := crc32.Update(crc32.ChecksumIEEE(body[:65536]), crc32.IEEETable, body[131072:196608])

	res, err := d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeKey, []devices.FileCRC32File{
		{Path: "/big.sfc"}, {Path: "/a.nes"}, {Path: "/small.sfc"}, {Path: "/missing"}})
	if err != nil {
		t.Fatal(err)
	}
	for i, w := range []devices.FileCRC32Result{
		{Size: uint32(len(body)), CRC32: keyBig, Header: sni.FileCRC32Header_FileCRC32HeaderCopier},
		{Size: uint32(len(nes) - 16), CRC32: crc32.ChecksumIEEE(nes[16:]), Header: sni.FileCRC32Header_FileCRC32Header16},
		{Size: uint32(len(small)), CRC32: crc32.ChecksumIEEE(small)},
		{Status: sni.FileCRC32Status_FileCRC32StatusNotFound},
	} {
		if res[i] != w {
			t.Fatalf("%d: %+v, want %+v", i, res[i], w)
		}
	}
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeKey, []devices.FileCRC32File{{Path: "/big.sfc", Offset: 1}})
	wantCode(t, err, codes.InvalidArgument)

	// firmware that reports key mode and ignores it
	sim.CRCKeyMode = false
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeKey, []devices.FileCRC32File{{Path: "/small.sfc"}})
	wantCode(t, err, codes.Unimplemented)

	// outside sd2snes+'s menu
	sim.CRCBusy = true
	_, err = d.FileCRC32(ctx, sni.FileCRC32Mode_FileCRC32ModeFile, []devices.FileCRC32File{{Path: "/small.sfc"}})
	wantCode(t, err, codes.Unavailable)
	sim.CRCBusy = false
	if r, err := crcOne(ctx, d, "/small.sfc", 0, 0); err != nil || r.CRC32 != crc32.ChecksumIEEE(small) {
		t.Fatalf("%+v %v", r, err)
	}
}
