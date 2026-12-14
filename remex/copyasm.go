package remex

import (
	"fmt"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes/asm"
)

// GenerateCopyAsm emits into a, assembled at $00:2C00, a routine that copies
// the data of WRAM writes (FXPAK addresses $F50000-$F6FFFF) into WRAM, for
// the NMI exec hook to run once: it clears $2C00 to disarm itself and jumps
// to the original NMI. The data follows the code. It returns the writes, or
// the parts of them, that did not fit.
func GenerateCopyAsm(a *asm.Emitter, writeRequests ...devices.MemoryWriteRequest) (remainder []devices.MemoryWriteRequest) {
	// sizeRoutine represents the total size of ASM code below without MVN blocks:
	const sizeRoutine = 22
	const sizeMVNBlock = 12

	writes := make([]devices.MemoryWriteRequest, 0, len(writeRequests))
	{
		// see how much data we can fit in our asm buffer:
		sizeRemaining := a.Cap() - sizeRoutine
		for i, w := range writeRequests {
			if sizeRemaining >= sizeMVNBlock+len(w.Data) {
				// enough room for the whole transfer:
				writes = append(writes, w)
				sizeRemaining -= sizeMVNBlock + len(w.Data)
			} else if txlen := sizeRemaining - sizeMVNBlock; txlen >= 1 {
				// enough room for at least 1 byte:

				// split off the remaining bytes for next time:
				remainder = append(
					remainder,
					devices.MemoryWriteRequest{
						RequestAddress: devices.AddressTuple{
							Address:       w.RequestAddress.Address + uint32(txlen),
							AddressSpace:  w.RequestAddress.AddressSpace,
							MemoryMapping: w.RequestAddress.MemoryMapping,
						},
						Data: w.Data[txlen:],
					},
				)
				// append the remaining writes to the remainder:
				remainder = append(remainder, writeRequests[i+1:]...)

				// now chop off what we can fit in this time:
				w.Data = w.Data[0:txlen]
				writes = append(writes, w)
				break
			} else {
				// append the remaining writes to the remainder:
				remainder = append(remainder, writeRequests[i:]...)
				break
			}
		}
	}

	a.SetBase(0x002C00)

	a.Comment("preserve registers:")

	// save flags; switch to 16-bit X,Y mode:
	a.PHP()
	a.REP(0x30)

	// MVN affects A, X, Y, DBR registers:
	a.PHA()
	a.PHX()
	a.PHY()
	a.PHB()

	expectedCodeSize := sizeRoutine + (sizeMVNBlock * len(writes))
	srcOffs := uint16(0x2C00 + expectedCodeSize)
	for _, write := range writes {
		data := write.Data
		size := uint16(len(data))
		targetFXPakProAddress := write.RequestAddress.Address
		destBank := uint8(0x7E + (targetFXPakProAddress-0xF5_0000)>>16)
		destOffs := uint16(targetFXPakProAddress & 0xFFFF)

		a.Comment(fmt.Sprintf("transfer $%04x bytes from $00:%04x to $%02x:%04x", size, srcOffs, destBank, destOffs))
		// A - Specifies the amount of bytes to transfer, minus 1
		a.LDA_imm16_w(size - 1)
		// X - Specifies the high and low bytes of the data source memory address
		a.LDX_imm16_w(srcOffs)
		// Y - Specifies the high and low bytes of the destination memory address
		a.LDY_imm16_w(destOffs)
		// MVN sets DBR to destination bank
		a.MVN(destBank, 0x00)

		srcOffs += size
	}
	// restore DBR register so the STZ_abs works correctly:
	a.PLB()

	a.Comment("disable NMI vector override:")
	a.LDA_imm16_w(0)
	a.STA_long(0x002C00)

	a.Comment("restore registers:")
	a.PLY()
	a.PLX()
	a.PLA()

	// restore flags
	a.PLP()

	a.Comment("jump to original NMI:")
	a.JMP_indirect(0xFFEA)

	// bug check: make sure emitted code is the expected size
	if actual, expected := a.Len(), expectedCodeSize; actual != expected {
		panic(fmt.Errorf("bug check: emitted code size %d != %d", actual, expected))
	}

	// copy in the data to be written to WRAM:
	for _, write := range writes {
		a.EmitBytes(write.Data)
	}

	return
}
