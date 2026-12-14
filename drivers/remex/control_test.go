package remex

import (
	"context"
	"slices"
	"testing"

	"github.com/alttpo/snes-devices/protos/sni"
	rx "github.com/alttpo/snes-devices/remex"
	"github.com/alttpo/snes-devices/remex/remexsim"
	"google.golang.org/grpc/codes"
)

// Tests of console control and device information through Remex ($04-$07)
// against remexsim.

func fetchInfo(t *testing.T, d *Device) (version, name, rom string) {
	t.Helper()
	v, err := d.FetchFields(context.Background(), sni.Field_DeviceVersion, sni.Field_DeviceName, sni.Field_RomFileName)
	if err != nil {
		t.Fatalf("FetchFields: %v", err)
	}
	return v[0], v[1], v[2]
}

// TestRemexControl_emulator: the sim as an emulator offers $04, $05 and $07,
// and they keep the session (and its region sets) in place.
func TestRemexControl_emulator(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	game := testData(4096, 1)
	if err := sim.WriteFile("/Roms/Game.sfc", game); err != nil {
		t.Fatal(err)
	}
	if err := sim.WriteFile("/Roms/noext", game); err != nil {
		t.Fatal(err)
	}
	if err := sim.WriteFile("/Roms/empty.sfc", nil); err != nil {
		t.Fatal(err)
	}

	version, name, rom := fetchInfo(t, d)
	if version != "remexsim" || name != "remexsim (emulated FXPAK)" || rom != "" {
		t.Fatalf("info = %q %q %q", version, name, rom)
	}

	// with no ROM loaded, there is nothing to reset
	wantCode(t, "ResetSystem without a game", d.ResetSystem(ctx), codes.FailedPrecondition)

	// a region set, to see that the session survives
	var s *rx.Session
	if err := withSession(d, ctx, func(ctx context.Context, rs *rx.Session) (err error) {
		s = rs
		_, err = rs.DefineSet(ctx, 3, []rx.Region{{Addr: 0xF50000, Size: 16}})
		return
	}); err != nil {
		t.Fatal(err)
	}

	if err := d.BootFile(ctx, "roms/game.sfc"); err != nil {
		t.Fatalf("BootFile: %v", err)
	}
	if g := sim.Game(); g != "/Roms/Game.sfc" {
		t.Fatalf("game = %q", g)
	}
	if _, _, rom = fetchInfo(t, d); rom != "/Roms/Game.sfc" {
		t.Fatalf("rom after boot = %q", rom)
	}
	if err := d.ResetSystem(ctx); err != nil {
		t.Fatalf("ResetSystem: %v", err)
	}

	wantCode(t, "BootFile missing", d.BootFile(ctx, "/roms/none.sfc"), codes.NotFound)
	wantCode(t, "BootFile folder", d.BootFile(ctx, "/roms"), codes.InvalidArgument)
	wantCode(t, "BootFile no extension", d.BootFile(ctx, "/roms/noext"), codes.InvalidArgument)
	wantCode(t, "BootFile empty", d.BootFile(ctx, "/roms/empty.sfc"), codes.InvalidArgument)
	wantCode(t, "BootFile /", d.BootFile(ctx, "/"), codes.InvalidArgument)

	// an emulator has no menu, and no legacy commands
	wantCode(t, "ResetToMenu", d.ResetToMenu(ctx), codes.Unimplemented)

	st := sim.Stats()
	if st.Boots != 1 || st.Resets != 1 || st.MenuResets != 0 {
		t.Errorf("stats: boots %d resets %d menu %d", st.Boots, st.Resets, st.MenuResets)
	}
	if err := withSession(d, ctx, func(ctx context.Context, rs *rx.Session) error {
		if rs != s {
			t.Errorf("the session changed")
		}
		_, err := rs.ReadSet(ctx, 3)
		return err
	}); err != nil {
		t.Fatalf("region set after boot and reset: %v", err)
	}
}

// TestRemexControl_menu: with a menu ($06), as on an FXPAK.
func TestRemexControl_menu(t *testing.T) {
	sim, d := newSimDeviceMenu(t)
	ctx := context.Background()
	if err := sim.WriteFile("/a.sfc", testData(512, 2)); err != nil {
		t.Fatal(err)
	}
	if _, _, rom := fetchInfo(t, d); rom != remexsim.MenuPath {
		t.Fatalf("rom in the menu = %q", rom)
	}
	// in the menu, both are accepted
	if err := d.ResetToMenu(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.ResetSystem(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.BootFile(ctx, "/A.SFC"); err != nil {
		t.Fatal(err)
	}
	if err := d.ResetToMenu(ctx); err != nil {
		t.Fatal(err)
	}
	if g := sim.Game(); g != "" {
		t.Fatalf("game after ResetToMenu = %q", g)
	}
	if _, _, rom := fetchInfo(t, d); rom != remexsim.MenuPath {
		t.Fatalf("rom after ResetToMenu = %q", rom)
	}
	if st := sim.Stats(); st.MenuResets != 1 || st.Resets != 1 || st.Boots != 1 {
		t.Errorf("stats = %+v", st)
	}
}

// newSimDeviceMenu is newSimDevice for a sim with a menu, set before the
// device reads the hello.
func newSimDeviceMenu(t *testing.T) (*remexsim.Device, *Device) {
	t.Helper()
	sim, err := remexsim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	sim.SetMenu(true)
	return newSimDeviceAt(t, sim)
}

func TestRemexControl_capabilities(t *testing.T) {
	caps := capabilitiesFor(remexsim.FeatureFilesystem | remexsim.FeatureInfo | remexsim.FeatureReset | remexsim.FeatureBoot)
	for _, c := range []sni.DeviceCapability{sni.DeviceCapability_ResetSystem, sni.DeviceCapability_BootFile, sni.DeviceCapability_GetFile} {
		if !slices.Contains(caps, c) {
			t.Errorf("missing %v", c)
		}
	}
	if slices.Contains(caps, sni.DeviceCapability_ResetToMenu) {
		t.Errorf("ResetToMenu without features bit 3")
	}
	caps = capabilitiesFor(remexsim.FeatureInfo | remexsim.FeatureReset | remexsim.FeatureBoot)
	if slices.Contains(caps, sni.DeviceCapability_GetFile) || !slices.Contains(caps, sni.DeviceCapability_BootFile) {
		t.Errorf("without the filesystem: %v", caps)
	}
	if len(baseCapabilities) != 5 {
		t.Errorf("baseCapabilities was changed: %v", baseCapabilities)
	}
}
