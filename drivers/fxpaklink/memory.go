package fxpaklink

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/drivers/fxpakpro"
	"github.com/alttpo/snes-devices/mapping"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/alttpo/snes/asm"
)

const (
	// the cartridge groups up to 8 ranges of up to 255 bytes in one USB transaction:
	maxRanges    = 8
	maxRangeSize = 255

	// size of the binary frames sent to the server:
	sendChunkSize = 1024

	wramStart = 0xF50000
	wramEnd   = 0xF70000

	// execBuffer is the block RAM in CMD space from which the cartridge's NMI hook runs code.
	execBuffer     = 0x2C00
	execBufferSize = 512
)

var (
	// execTimeout bounds the wait for the game to run the code placed in execBuffer.
	execTimeout = 5 * time.Second
	execPoll    = 10 * time.Millisecond
)

func (d *Device) RequiresMemoryMappingForAddressSpace(_ context.Context, addressSpace sni.AddressSpace) (bool, error) {
	return addressSpace != sni.AddressSpace_Raw && addressSpace != sni.AddressSpace_FxPakPro, nil
}

func (d *Device) RequiresMemoryMappingForAddress(ctx context.Context, address devices.AddressTuple) (bool, error) {
	return d.RequiresMemoryMappingForAddressSpace(ctx, address.AddressSpace)
}

// split resolves a FxPakPro space address to a usb2snes space. SNI places the CMD space at $01xxxxxx.
func split(address uint32) (space string, addr uint32) {
	if address>>24 == 0x01 {
		return spaceCMD, address & 0x00_FFFFFF
	}
	return spaceSNES, address
}

type memRange struct {
	addr uint32
	data []byte // destination of a read, or source of a write
}

func operandsOf(ranges []memRange) []string {
	operands := make([]string, 0, len(ranges)*2)
	for _, r := range ranges {
		operands = append(operands, hexOperand(r.addr), hexOperand(uint32(len(r.data))))
	}
	return operands
}

// readRequest is one GetAddress: up to maxRanges ranges of one space.
type readRequest struct {
	space string
	batch []memRange
	total int
}

func readRequests(reqs []readRequest, space string, ranges []memRange) []readRequest {
	for len(ranges) > 0 {
		n := min(len(ranges), maxRanges)
		r := readRequest{space: space, batch: ranges[:n]}
		for _, m := range r.batch {
			r.total += len(m.data)
		}
		reqs = append(reqs, r)
		ranges = ranges[n:]
	}
	return reqs
}

func readRanges(c *client, space string, ranges []memRange) error {
	return readPipelined(c, readRequests(nil, space, ranges))
}

// The Link takes about 50 ms to answer any request, but answers requests that arrive together in about that
// same time, so reads are sent ahead of their replies. The window keeps the replies in flight small enough
// that the Link is never left waiting for room to send while we are still sending.
const (
	maxInFlight      = 8
	maxInFlightBytes = 16 << 10
)

func readPipelined(c *client, reqs []readRequest) error {
	sent, inFlight := 0, 0
	for received := range reqs {
		for sent < len(reqs) && sent-received < maxInFlight &&
			(sent == received || inFlight+reqs[sent].total <= maxInFlightBytes) {
			if err := c.send("GetAddress", reqs[sent].space, operandsOf(reqs[sent].batch)...); err != nil {
				return err
			}
			inFlight += reqs[sent].total
			sent++
		}

		// the reply is the concatenation of all ranges, in order:
		batch := reqs[received].batch
		i, offset := 0, 0
		err := c.readBinary(reqs[received].total, replyTimeout, func(p []byte) error {
			for len(p) > 0 {
				k := copy(batch[i].data[offset:], p)
				p = p[k:]
				offset += k
				if offset == len(batch[i].data) {
					i, offset = i+1, 0
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		inFlight -= reqs[received].total
	}
	return nil
}

func sendChunks(c *client, p []byte) error {
	for len(p) > 0 {
		n := min(len(p), sendChunkSize)
		if err := c.sendBinary(p[:n]); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

func writeRanges(c *client, space string, ranges []memRange) error {
	for len(ranges) > 0 {
		n := min(len(ranges), maxRanges)
		batch := ranges[:n]
		ranges = ranges[n:]

		var payload []byte
		for _, r := range batch {
			payload = append(payload, r.data...)
		}

		if err := c.send("PutAddress", space, operandsOf(batch)...); err != nil {
			return err
		}
		if err := sendChunks(c, payload); err != nil {
			return err
		}
	}
	return nil
}

// splitRanges breaks a write into ranges the cartridge accepts.
func splitRanges(ranges []memRange, addr uint32, data []byte) []memRange {
	for len(data) > 0 {
		n := min(len(data), maxRangeSize)
		ranges = append(ranges, memRange{addr: addr, data: data[:n]})
		addr += uint32(n)
		data = data[n:]
	}
	return ranges
}

func (d *Device) MultiReadMemory(ctx context.Context, reads ...devices.MemoryReadRequest) ([]devices.MemoryReadResponse, error) {
	rsp := make([]devices.MemoryReadResponse, len(reads))
	var snes, cmd []memRange

	for j, read := range reads {
		deviceAddress, err := mapping.TranslateAddress(read.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
		rsp[j] = devices.MemoryReadResponse{
			RequestAddress: read.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       deviceAddress,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: read.RequestAddress.MemoryMapping,
			},
			Data: make([]byte, read.Size),
		}
		if read.Size <= 0 {
			continue
		}

		space, addr := split(deviceAddress)
		if space == spaceCMD {
			cmd = append(cmd, memRange{addr, rsp[j].Data})
		} else {
			snes = append(snes, memRange{addr, rsp[j].Data})
		}
	}

	reqs := readRequests(readRequests(nil, spaceSNES, snes), spaceCMD, cmd)
	if len(reqs) == 0 {
		return rsp, nil
	}
	if err := d.read(ctx, reqs); err != nil {
		return nil, err
	}
	return rsp, nil
}

// readJob is a read waiting for the connection. Applications poll memory all the time (LiveSplit about 30
// times a second), and their reads are sent together: each one then costs a share of the Link's delay
// instead of all of it.
type readJob struct {
	reqs []readRequest
	done chan error // receives the result once
}

// read runs reqs, together with the reads of other applications that are waiting at the same time.
func (d *Device) read(ctx context.Context, reqs []readRequest) error {
	job := &readJob{reqs: reqs, done: make(chan error, 1)}
	d.readMu.Lock()
	d.readQueue = append(d.readQueue, job)
	d.readMu.Unlock()

	for {
		select {
		case err := <-job.done:
			return err
		case <-ctx.Done():
			// if a round has taken the job already, it writes into buffers nobody reads any more: harmless.
			d.unqueue(job)
			return ctx.Err()
		case d.busy <- struct{}{}:
		}

		// the connection is ours: the round before may have run this job already.
		select {
		case err := <-job.done:
			d.unlock()
			return err
		default:
		}
		if err := ctx.Err(); err != nil {
			d.unqueue(job)
			d.unlock()
			return err
		}
		d.readRound(ctx)
		d.unlock()
	}
}

// readRound runs every read waiting in the queue in one exchange. The lock must be held.
func (d *Device) readRound(ctx context.Context) {
	d.readMu.Lock()
	jobs := d.readQueue
	d.readQueue = nil
	d.readMu.Unlock()
	if len(jobs) == 0 {
		return
	}

	refused, err := d.readJobs(ctx, jobs)
	if refused && len(jobs) > 1 {
		// one application asked for something the Link refuses, which must not fail the others: each is tried
		// alone to find out whose it was.
		for i, job := range jobs {
			_, err = d.readJobs(ctx, []*readJob{job})
			if err != nil && ctx.Err() != nil {
				d.requeue(jobs[i:])
				return
			}
			job.done <- err
		}
		return
	}

	if err != nil && ctx.Err() != nil {
		// the exchange ended because the application that ran it gave up; the others have not, and their
		// reads are put back for the next round.
		d.requeue(jobs)
		return
	}
	for _, job := range jobs {
		job.done <- err
	}
}

// readJobs runs the reads of jobs in one exchange. refused says the Link turned it down.
func (d *Device) readJobs(ctx context.Context, jobs []*readJob) (refused bool, err error) {
	var all []readRequest
	for _, job := range jobs {
		all = append(all, job.reqs...)
	}
	err = d.doLocked(ctx, "read memory", true, func(c *client) error {
		err := readPipelined(c, all)
		refused = isRefusal(err)
		return err
	})
	return refused, err
}

// requeue puts jobs back at the head of the queue.
func (d *Device) requeue(jobs []*readJob) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	d.readQueue = append(slices.Clone(jobs), d.readQueue...)
}

func (d *Device) unqueue(job *readJob) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	d.readQueue = slices.DeleteFunc(d.readQueue, func(j *readJob) bool { return j == job })
}

func (d *Device) MultiWriteMemory(ctx context.Context, writes ...devices.MemoryWriteRequest) ([]devices.MemoryWriteResponse, error) {
	rsp := make([]devices.MemoryWriteResponse, len(writes))
	var snes, cmd []memRange
	var wram []devices.MemoryWriteRequest

	for j, write := range writes {
		deviceAddress, err := mapping.TranslateAddress(write.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
		rsp[j] = devices.MemoryWriteResponse{
			RequestAddress: write.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       deviceAddress,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: write.RequestAddress.MemoryMapping,
			},
			Size: len(write.Data),
		}
		if len(write.Data) == 0 {
			continue
		}

		// the $F5xxxx area is only a copy of WRAM, so writing there would change nothing on the console:
		if deviceAddress >= wramStart && deviceAddress < wramEnd {
			if int(deviceAddress)+len(write.Data) > wramEnd {
				return nil, fmt.Errorf("%s: write at $%06x runs past the end of WRAM", driverName, deviceAddress)
			}
			wram = append(wram, devices.MemoryWriteRequest{
				RequestAddress: rsp[j].DeviceAddress,
				Data:           write.Data,
			})
			continue
		}

		space, addr := split(deviceAddress)
		if space == spaceCMD {
			cmd = splitRanges(cmd, addr, write.Data)
		} else {
			snes = splitRanges(snes, addr, write.Data)
		}
	}

	if err := d.lock(ctx); err != nil {
		return nil, err
	}
	defer d.unlock()

	if len(snes)+len(cmd) > 0 {
		err := d.doLocked(ctx, "write memory", false, func(c *client) error {
			if err := writeRanges(c, spaceSNES, snes); err != nil {
				return err
			}
			if err := writeRanges(c, spaceCMD, cmd); err != nil {
				return err
			}
			return c.sync()
		})
		if err != nil {
			return nil, err
		}
	}

	if len(wram) > 0 {
		var notRun error
		armed := false // whether the console still holds a routine it has not run
		err := d.doLocked(ctx, "write WRAM", false, func(c *client) error {
			err := writeWRAM(ctx, c, wram, &armed)
			if errors.Is(err, errNotRun) {
				// the connection is fine; the running game just cannot do this:
				notRun = err
				return nil
			}
			return err
		})
		if err != nil {
			if armed {
				d.disarm()
			}
			return nil, err
		}
		if notRun != nil {
			return nil, devices.DeviceNonFatal(fmt.Sprintf("%s: write WRAM: %v", driverName, notRun), notRun)
		}
	}

	return rsp, nil
}

var errNotRun = errors.New("the console did not run the write code (menu, enhancement chip game or in-game hook off?)")

// writeWRAM changes console memory the same way the USB driver does: the console itself runs a generated
// copy routine from the cartridge's NMI hook.
func writeWRAM(ctx context.Context, c *client, writes []devices.MemoryWriteRequest, armed *bool) error {
	for len(writes) > 0 {
		var code [execBufferSize]byte
		a := asm.NewEmitter(code[:], true)
		writes = fxpakpro.GenerateCopyAsm(a, writes...)
		if a.Len() > len(code) {
			return fmt.Errorf("too much WRAM data for the command buffer; %d > %d", a.Len(), len(code))
		}

		// wait for any previous routine to have finished:
		if err := awaitExec(ctx, c); err != nil {
			return err
		}
		*armed = true
		if err := writeRanges(c, spaceCMD, splitRanges(nil, execBuffer, code[:a.Len()])); err != nil {
			return err
		}
		if err := awaitExec(ctx, c); err != nil {
			if errors.Is(err, errNotRun) {
				// disarm the routine: the write is reported as failed, so it must not happen later, when the
				// hook runs again (in another game, say).
				if cancelErr := clearExec(c); cancelErr != nil {
					return cancelErr
				}
				*armed = false
			}
			return err
		}
		*armed = false
	}
	return nil
}

// clearExec empties the command buffer: a zero first byte is what the console waits for.
func clearExec(c *client) error {
	if err := writeRanges(c, spaceCMD, []memRange{{addr: execBuffer, data: []byte{0}}}); err != nil {
		return err
	}
	return c.sync()
}

// disarm takes back a routine left in the command buffer by a write that was abandoned, on a new connection
// since the one it was sent on is closed. The write was reported as failed, so it must not happen later.
// The lock must be held.
func (d *Device) disarm() {
	ctx, cancel := context.WithTimeout(context.Background(), replyTimeout)
	defer cancel()
	if err := d.doLocked(ctx, "cancel WRAM write", false, clearExec); err != nil {
		log.Printf("%s: %v\n", driverName, err)
	}
}

// awaitExec waits until the command buffer is free, which the routine signals by clearing its first byte.
func awaitExec(ctx context.Context, c *client) error {
	check := []byte{0}
	deadline := time.Now().Add(execTimeout)
	for {
		if err := readRanges(c, spaceCMD, []memRange{{addr: execBuffer, data: check}}); err != nil {
			return err
		}
		if check[0] == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errNotRun
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(execPoll):
		}
	}
}
