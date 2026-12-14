package fxpakpro

import (
	"context"
	"fmt"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/mapping"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/alttpo/snes/asm"
	"github.com/alttpo/snes/timing"
	"runtime/trace"
	"time"
)

type subspace int

const (
	spaceSNES subspace = 0
	spaceCMD  subspace = 1
)

func (d *Device) RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (bool, error) {
	if addressSpace == sni.AddressSpace_Raw {
		return false, nil
	}
	if addressSpace == sni.AddressSpace_FxPakPro {
		return false, nil
	}
	return true, nil
}

func (d *Device) RequiresMemoryMappingForAddress(ctx context.Context, address devices.AddressTuple) (bool, error) {
	if address.AddressSpace == sni.AddressSpace_Raw {
		return false, nil
	}
	if address.AddressSpace == sni.AddressSpace_FxPakPro {
		return false, nil
	}
	return true, nil
}

func (d *Device) MultiReadMemory(
	ctx context.Context,
	reads ...devices.MemoryReadRequest,
) (mrsp []devices.MemoryReadResponse, err error) {
	// make all the response structs and preallocate Data buffers:
	mrsp = make([]devices.MemoryReadResponse, len(reads))
	for j, read := range reads {
		mrsp[j] = devices.MemoryReadResponse{
			RequestAddress: read.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       0,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: read.RequestAddress.MemoryMapping,
			},
			Data: make([]byte, read.Size),
		}

		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(
			read.RequestAddress,
			sni.AddressSpace_FxPakPro,
		)
		if err != nil {
			return nil, err
		}
	}

	subctx, unlock, err := d.lockOp(ctx, "read memory")
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Regions can only be read from one space at a time, so collect the SNES
	// and CMD space reads separately:
	var regions [2][]region
	var targets [2][][]byte
	limit := d.regionLimit()
	for j := range reads {
		space, addr := splitSpace(mrsp[j].DeviceAddress.Address)
		regions[space] = splitRegions(addr, len(mrsp[j].Data), limit, regions[space])
		targets[space] = append(targets[space], mrsp[j].Data)
	}

	for space, pakSpace := range [2]space{SpaceSNES, SpaceCMD} {
		if len(regions[space]) == 0 {
			continue
		}
		var data []byte
		data, err = d.readRegions(subctx, pakSpace, regions[space])
		if err != nil {
			return nil, err
		}
		for _, t := range targets[space] {
			data = data[copy(t, data):]
		}
	}

	return
}

// splitSpace tells a CMD space address ($01xxxxxx) from an SNES one, and
// returns the address within its space.
func splitSpace(addr uint32) (subspace, uint32) {
	if addr>>24 == 0x01 {
		return spaceCMD, addr & 0x00_FFFFFF
	}
	return spaceSNES, addr
}

func (d *Device) MultiWriteMemory(
	ctx context.Context,
	writes ...devices.MemoryWriteRequest,
) (mrsp []devices.MemoryWriteResponse, err error) {
	// make all the response structs:
	mrsp = make([]devices.MemoryWriteResponse, len(writes))
	for j, write := range writes {
		mrsp[j] = devices.MemoryWriteResponse{
			RequestAddress: write.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       0,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: write.RequestAddress.MemoryMapping,
			},
			Size: len(write.Data),
		}

		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(
			write.RequestAddress,
			sni.AddressSpace_FxPakPro,
		)
		if err != nil {
			return nil, err
		}
	}

	// lock the device for this entire sequence to avoid interruptions:
	subctx, unlock, err := d.lockOp(ctx, "write memory")
	if err != nil {
		return nil, err
	}
	defer unlock()

	// pick out WRAM writes:
	wramWrites := make([]devices.MemoryWriteRequest, 0, len(writes))

	var regions [2][]region
	var data [2][]byte
	limit := d.regionLimit()
	for j, request := range writes {
		startAddr := mrsp[j].DeviceAddress.Address

		// separate out WRAM writes to be handled specially:
		if startAddr >= 0xF50000 && startAddr < 0xF70000 {
			wramWrites = append(wramWrites, devices.MemoryWriteRequest{
				RequestAddress: mrsp[j].DeviceAddress,
				Data:           request.Data,
			})
			continue
		}

		space, addr := splitSpace(startAddr)
		regions[space] = splitRegions(addr, len(request.Data), limit, regions[space])
		data[space] = append(data[space], request.Data...)
	}

	for space, pakSpace := range [2]space{SpaceSNES, SpaceCMD} {
		if len(regions[space]) == 0 {
			continue
		}
		if err = d.writeRegions(subctx, pakSpace, regions[space], data[space]); err != nil {
			return
		}
	}

	// handle WRAM writes using USB EXE feature of fxpakpro:
	remainingWRAMWrites := wramWrites[:]
	for len(remainingWRAMWrites) > 0 {
		code := [512]byte{}
		a := asm.NewEmitter(code[:], true)

		// generate a copy routine to write data into WRAM and return the remaining writes that didn't fit:
		remainingWRAMWrites = GenerateCopyAsm(a, remainingWRAMWrites...)

		if debugLog != nil {
			a.WriteTextTo(debugLog.Writer())
		}

		if actual, expected := a.Len(), len(code); actual > expected {
			return nil, fmt.Errorf(
				"fxpakpro: too much WRAM data for the snescmd buffer; %d > %d",
				actual,
				expected,
			)
		}

		// The exec hook runs the routine at $2C00 in the next NMI once its
		// first byte is nonzero, and the device writes regions in order: the
		// rest of the routine goes first, and its first byte last, so that the
		// hook cannot run a routine still being written.
		codeBytes := append(append([]byte(nil), code[1:a.Len()]...), code[0])
		codeRegions := append(splitRegions(0x2C01, len(codeBytes)-1, 255, nil), region{addr: 0x2C00, size: 1})
		if actual, expected := len(codeRegions), 8; actual > expected {
			return nil, fmt.Errorf(
				"fxpakpro: too many VPUT chunks to write WRAM data with; %d > %d",
				actual,
				expected,
			)
		}

		// await 5 seconds in game-frames for USB EXE:
		awaitctx, awaitcancel := context.WithTimeout(subctx, timing.Frame*60*5)

		// VGET to await USB EXE availability:
		{
			var ok bool
			ok, err = d.awaitUSBEXE(awaitctx)
			if err != nil {
				awaitcancel()
				err = fmt.Errorf("fxpakpro: could not acquire USB EXE pre-write: %w", err)
				return
			}
			if !ok {
				awaitcancel()
				err = fmt.Errorf("fxpakpro: could not acquire USB EXE pre-write")
				return
			}
		}

		// VPUT command to CMD space:
		err = d.writeRegions(awaitctx, SpaceCMD, codeRegions, codeBytes)
		if err != nil {
			awaitcancel()
			err = fmt.Errorf("fxpakpro: could not VPUT to USB EXE: %w", err)
			return
		}

		// await USB EXE availability to validate the write was completed:
		{
			var ok bool
			ok, err = d.awaitUSBEXE(awaitctx)
			if err != nil {
				awaitcancel()
				err = fmt.Errorf("fxpakpro: could not acquire USB EXE post-write: %w", err)
				return
			}
			if !ok {
				awaitcancel()
				err = fmt.Errorf("fxpakpro: could not acquire USB EXE post-write")
				return
			}
		}

		awaitcancel()
	}

	return
}

func (d *Device) awaitUSBEXE(ctx context.Context) (ok bool, err error) {
	ctx, task := trace.NewTask(ctx, "awaitUSBEXE")
	defer task.End()

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(time.Second * 5)
	}

	for time.Now().Before(deadline) {
		tmpctx, tmpcancel := context.WithTimeout(ctx, time.Second)
		var check []byte
		check, err = d.readRegions(tmpctx, SpaceCMD, []region{{addr: 0x2C00, size: 1}})
		tmpcancel()
		if err != nil {
			return
		}
		if check[0] == 0 {
			ok = true
			err = nil
			return
		}
	}

	err = context.DeadlineExceeded
	return
}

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
