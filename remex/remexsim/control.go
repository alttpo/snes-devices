package remexsim

// Console control and device information, opcodes $04-$07 (REMEX.md section
// 15). By default the device behaves as an emulator (section 14.2): it offers
// $04, $05 and, with the filesystem on, $07, but not $06. SetMenu(true) adds
// $06 and a menu, as on an FXPAK.

import (
	"encoding/binary"
	"strings"
)

const (
	opInfo      = 0x04
	opReset     = 0x05
	opMenuReset = 0x06
	opBoot      = 0x07

	// hello features bits 1-4
	FeatureInfo      = 1 << 1
	FeatureReset     = 1 << 2
	FeatureMenuReset = 1 << 3
	FeatureBoot      = 1 << 4

	// MenuPath is the ROM path $04 reports while the menu runs (SetMenu).
	MenuPath = "/sd2snes/m3nu.bin"
)

// console is the simulated console's state.
type console struct {
	menu    bool   // the device has a menu ($06)
	running bool   // a game is running
	rom     string // the ROM loaded last; MenuPath while the menu runs
	version string
	name    string
}

func newConsole() console {
	return console{version: "remexsim", name: "remexsim (emulated FXPAK)"}
}

func (d *Device) consoleFeatures() uint32 {
	f := uint32(FeatureInfo | FeatureReset)
	if d.console.menu {
		f |= FeatureMenuReset
	}
	if d.fs.enabled {
		f |= FeatureBoot
	}
	return f
}

func (d *Device) handleControl(op uint8, pl []byte) (status, []byte) {
	switch op {
	case opInfo:
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		p := make([]byte, 10, 64)
		binary.LittleEndian.PutUint32(p, d.FWVersion)
		if d.console.running {
			p[8] = 1
		}
		p = append(p, byte(len(d.console.version)))
		p = append(p, d.console.version...)
		p = append(p, byte(len(d.console.name)))
		p = append(p, d.console.name...)
		p = binary.LittleEndian.AppendUint16(p, uint16(len(d.console.rom)))
		return statusOK, append(p, d.console.rom...)

	case opReset:
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		if !d.console.running && !d.console.menu {
			// an emulator with no ROM loaded
			return statusNotAvailable, nil
		}
		d.stats.Resets++
		return statusOK, nil

	case opMenuReset:
		if !d.console.menu {
			return statusNotAvailable, nil
		}
		if len(pl) != 0 {
			return statusBadLength, nil
		}
		if d.console.running {
			d.stats.MenuResets++
			d.console.running = false
			d.console.rom = MenuPath
		}
		return statusOK, nil

	case opBoot:
		return d.boot(pl)
	}
	return statusBadOpcode, nil
}

// boot checks a $07 request in the firmware's order and "loads" the file.
func (d *Device) boot(pl []byte) (status, []byte) {
	fs := d.fs
	if !fs.enabled {
		return statusNotAvailable, nil
	}
	r := &request{pl: pl}
	flags := r.u8()
	path := r.path()
	if !r.end() {
		return statusBadLength, nil
	}
	if !fs.mounted {
		return statusNotAvailable, nil
	}
	if fs.msu {
		// the firmware returns to the menu first; the boot then succeeds
		d.stats.MenuResets++
	}
	comps, e := fs.checkPath(path, false)
	if e != nil {
		return fail(e)
	}
	if flags != 0 {
		return statusBadArgument, nil
	}
	n, e := fs.lookup(comps)
	if e != nil {
		return fail(e)
	}
	if n.dir || !strings.Contains(n.name, ".") {
		return statusBadArgument, nil
	}
	if n.writers > 0 {
		return fail(ioErr(FRLocked))
	}
	if len(n.data) == 0 {
		return statusBadArgument, nil
	}
	var stored []string
	for p := n; p != fs.root; p = p.parent {
		stored = append([]string{p.name}, stored...)
	}
	d.console.rom = "/" + strings.Join(stored, "/")
	d.console.running = true
	fs.msu = false
	d.stats.Boots++
	return statusOK, nil
}

// --- test setup and inspection ---

// SetMenu makes the device behave as an FXPAK: it offers $06, and runs its
// menu until a ROM is booted. Without it, it behaves as an emulator.
func (d *Device) SetMenu(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.console.menu = on
	if on && !d.console.running {
		d.console.rom = MenuPath
	}
}

// SetGame sets the running game's ROM path as $04 reports it ("" for none: the
// menu, or no ROM loaded).
func (d *Device) SetGame(rom string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.console.running = rom != ""
	d.console.rom = rom
	if rom == "" && d.console.menu {
		d.console.rom = MenuPath
	}
}

// Game returns the running game's ROM path, or "" when none runs.
func (d *Device) Game() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.console.running {
		return ""
	}
	return d.console.rom
}
