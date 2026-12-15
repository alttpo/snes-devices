package fxpakpro

import (
	"context"
	"fmt"
)

// Memory reads and writes go out as VGET/VPUT (8 regions of up to 255 bytes
// per command), or while watches are running as $16/$17 inside their session
// (up to 126 regions of up to 256 bytes per command), so that they do not end
// it.

// regionLimit is the largest region the current mode sends.
func (d *Device) regionLimit() int {
	if d.watch.active() {
		return maxRegionSize
	}
	return 255
}

// splitRegions cuts [addr, addr+size) into regions of at most limit bytes.
func splitRegions(addr uint32, size, limit int, into []region) []region {
	for size > 0 {
		n := min(size, limit)
		into = append(into, region{addr: addr, size: n})
		addr += uint32(n)
		size -= n
	}
	return into
}

// batches cuts regions into batches of at most n.
func batches(regions []region, n int) (b [][]region) {
	for len(regions) > 0 {
		k := min(len(regions), n)
		b = append(b, regions[:k])
		regions = regions[k:]
	}
	return
}

func regionsTotal(regions []region) (n int) {
	for _, r := range regions {
		n += r.size
	}
	return
}

// readRegions reads regions in space sp, and returns their data concatenated.
// The caller holds the operation lock.
func (d *Device) readRegions(ctx context.Context, sp space, regions []region) ([]byte, error) {
	out := make([]byte, 0, regionsTotal(regions))
	if !d.watch.active() {
		for _, b := range batches(regions, 8) {
			data, err := transact(d, ctx, "vget", func(ctx context.Context, _ *txn) ([]byte, error) {
				return d.legacyGetIO(ctx, sp, b)
			})
			if err != nil {
				return nil, err
			}
			out = append(out, data...)
		}
		return out, nil
	}
	for _, b := range batches(regions, maxSessionRegions) {
		data, err := sessionTransact(d, ctx, "watch get", func(ctx context.Context, _ *txn, s *session) ([]byte, error) {
			if s == nil {
				return d.legacyGetIO(ctx, sp, b)
			}
			return s.get(ctx, sp, b)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, data...)
	}
	return out, nil
}

// writeRegions writes data, the regions' bytes concatenated, to regions in
// space sp. The caller holds the operation lock.
func (d *Device) writeRegions(ctx context.Context, sp space, regions []region, data []byte) error {
	if !d.watch.active() {
		for _, b := range batches(regions, 8) {
			n := regionsTotal(b)
			bd := data[:n]
			data = data[n:]
			_, err := transact(d, ctx, "vput", func(ctx context.Context, _ *txn) (struct{}, error) {
				return struct{}{}, d.legacyPutIO(ctx, sp, b, bd)
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	for _, b := range batches(regions, maxSessionRegions) {
		n := regionsTotal(b)
		bd := data[:n]
		data = data[n:]
		_, err := sessionTransact(d, ctx, "watch put", func(ctx context.Context, _ *txn, s *session) (struct{}, error) {
			if s == nil {
				return struct{}{}, d.legacyPutIO(ctx, sp, b, bd)
			}
			return struct{}{}, s.put(ctx, sp, b, bd)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// legacyGetIO reads regions with VGETs, re-cut to the VGET limits. It runs
// inside a transaction with no session open.
func (d *Device) legacyGetIO(ctx context.Context, sp space, regions []region) ([]byte, error) {
	var small []region
	for _, r := range regions {
		small = splitRegions(r.addr, r.size, 255, small)
	}
	out := make([]byte, 0, regionsTotal(small))
	for _, b := range batches(small, 8) {
		data, err := d.vgetIO(ctx, sp, b)
		if err != nil {
			return nil, err
		}
		out = append(out, data...)
	}
	return out, nil
}

// legacyPutIO writes regions with VPUTs, re-cut to the VPUT limits. It runs
// inside a transaction with no session open.
func (d *Device) legacyPutIO(ctx context.Context, sp space, regions []region, data []byte) error {
	var small []region
	for _, r := range regions {
		small = splitRegions(r.addr, r.size, 255, small)
	}
	for _, b := range batches(small, 8) {
		n := regionsTotal(b)
		if err := d.vputIO(ctx, sp, b, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// vgetIO is one VGET of up to 8 regions of up to 255 bytes. It runs inside a
// transaction.
func (d *Device) vgetIO(ctx context.Context, sp space, regions []region) ([]byte, error) {
	if len(regions) > 8 {
		return nil, fmt.Errorf("VGET cannot accept more than 8 chunks")
	}
	sb := make([]byte, 64)
	copy(sb, "USBA")
	sb[4] = byte(OpVGET)
	sb[5] = byte(sp)
	sb[6] = byte(FlagDATA64B | FlagNORESP)
	total := 0
	for i, r := range regions {
		if r.size > 255 {
			return nil, fmt.Errorf("VGET chunk size %d cannot exceed 255 bytes", r.size)
		}
		putRegion(sb[32+4*i:], r)
		total += r.size
	}
	tracef("VGET space %d, %d bytes: %s\n", sp, total, regionsString(regions))
	if err := sendSerial(ctx, d.f, sb); err != nil {
		return nil, d.FatalError(err)
	}
	expected := uint32((total + 63) &^ 63)
	rsp := make([]byte, expected)
	if err := recvSerial(ctx, d.f, rsp, expected); err != nil {
		return nil, d.FatalError(err)
	}
	return rsp[:total], nil
}

// vputIO is one VPUT of up to 8 regions of up to 255 bytes. It runs inside a
// transaction.
func (d *Device) vputIO(ctx context.Context, sp space, regions []region, data []byte) error {
	if len(regions) > 8 {
		return fmt.Errorf("VPUT cannot accept more than 8 chunks")
	}
	sb := make([]byte, 64)
	copy(sb, "USBA")
	sb[4] = byte(OpVPUT)
	sb[5] = byte(sp)
	sb[6] = byte(FlagDATA64B | FlagNORESP)
	for i, r := range regions {
		if r.size > 255 {
			return fmt.Errorf("VPUT chunk data size %d cannot exceed 255 bytes", r.size)
		}
		putRegion(sb[32+4*i:], r)
	}
	tracef("VPUT space %d, %d bytes: %s\n", sp, len(data), regionsString(regions))
	whole := make([]byte, (len(data)+63)&^63)
	copy(whole, data)
	if err := sendSerial(ctx, d.f, sb); err != nil {
		return d.FatalError(err)
	}
	if err := sendSerial(ctx, d.f, whole); err != nil {
		return d.FatalError(err)
	}
	return nil
}
