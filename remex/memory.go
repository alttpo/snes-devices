package remex

import (
	"context"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/mapping"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// Memory is addressed as on the FXPAK Pro: sni.AddressSpace_FxPakPro, with
// CMD space ($2A00-$2DFF) at $01002A00.

func (d *Device) RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (bool, error) {
	return addressSpace != sni.AddressSpace_Raw && addressSpace != sni.AddressSpace_FxPakPro, nil
}

func (d *Device) RequiresMemoryMappingForAddress(ctx context.Context, address devices.AddressTuple) (bool, error) {
	return d.RequiresMemoryMappingForAddressSpace(ctx, address.AddressSpace)
}

// NewReadResponses makes the responses for reads, with their FXPAK Pro
// addresses filled in and their data allocated.
func NewReadResponses(reads []devices.MemoryReadRequest) ([]devices.MemoryReadResponse, error) {
	mrsp := make([]devices.MemoryReadResponse, len(reads))
	for j, read := range reads {
		mrsp[j] = devices.MemoryReadResponse{
			RequestAddress: read.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: read.RequestAddress.MemoryMapping,
			},
			Data: make([]byte, read.Size),
		}
		var err error
		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(read.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
	}
	return mrsp, nil
}

// NewWriteResponses makes the responses for writes, with their FXPAK Pro
// addresses filled in.
func NewWriteResponses(writes []devices.MemoryWriteRequest) ([]devices.MemoryWriteResponse, error) {
	mrsp := make([]devices.MemoryWriteResponse, len(writes))
	for j, write := range writes {
		mrsp[j] = devices.MemoryWriteResponse{
			RequestAddress: write.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: write.RequestAddress.MemoryMapping,
			},
			Size: len(write.Data),
		}
		var err error
		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(write.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
	}
	return mrsp, nil
}

func (d *Device) noSession() error {
	return d.NonFatalError(devices.WithCode(codes.Unimplemented, ErrUnsupported))
}

func (d *Device) MultiReadMemory(ctx context.Context, reads ...devices.MemoryReadRequest) ([]devices.MemoryReadResponse, error) {
	mrsp, err := NewReadResponses(reads)
	if err != nil {
		return nil, err
	}
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		return d.ReadMemoryWith(ctx, s, mrsp)
	})
	if err != nil {
		return nil, err
	}
	return mrsp, nil
}

func (d *Device) MultiWriteMemory(ctx context.Context, writes ...devices.MemoryWriteRequest) ([]devices.MemoryWriteResponse, error) {
	mrsp, err := NewWriteResponses(writes)
	if err != nil {
		return nil, err
	}
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		return d.WriteMemoryWith(ctx, s, mrsp, writes)
	})
	if err != nil {
		return nil, err
	}
	return mrsp, nil
}
