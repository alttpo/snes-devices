package remex

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/remex/remexsim"
	"google.golang.org/grpc/codes"
)

// Tests of the Remex client against remexsim, a simulated emulated device on
// TCP with a frame clock.

const (
	simCounter = 0xF50000 // WRAM $7E:0000, the SNES-side frame counter
	simData    = 0xF50100 // WRAM $7E:0100, data the SNES updates every frame
	simDataLen = 0x400
)

// simFrame fills the watched data for a frame so that every byte can be
// checked against the counter value that frame ends with.
func simFrame(frame uint64, mem []byte) {
	for i := range simDataLen {
		mem[simData+i] = byte(frame) + byte(i)
	}
}

// checkSimData reports whether data is what simFrame wrote for the frame whose
// counter value is counter, starting at offset off into the data.
func checkSimData(counter uint8, off int, data []byte) bool {
	for i, b := range data {
		if b != counter+byte(off+i) {
			return false
		}
	}
	return true
}

func newSimDevice(t *testing.T) (*remexsim.Device, *Device) {
	t.Helper()
	sim, err := remexsim.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	dev, err := testDriver.openDevice(&url.URL{Scheme: driverName, Host: sim.Addr()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	d := dev.(*Device)
	t.Cleanup(func() { _ = d.Close() })
	return sim, d
}

func runSimFrames(t *testing.T, sim *remexsim.Device) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sim.RunFrames(ctx, simCounter, remexsim.NTSCFrameRate, simFrame)
	}()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
}

// rateCheck collects watch events and checks them against the frame clock.
type rateCheck struct {
	t     *testing.T
	name  string
	every int // frames between events

	n       int
	skipped uint32
	gaps    int
	bad     int
	last    uint8
	first   time.Time
	end     time.Time
}

func (rc *rateCheck) event(counter uint8, skipped uint32, data []byte) {
	now := time.Now()
	if rc.n == 0 {
		rc.first = now
	} else if counter != rc.last+uint8(rc.every) {
		rc.gaps++
	}
	rc.end = now
	rc.n++
	rc.last = counter
	rc.skipped += skipped
	if !checkSimData(counter, 0, data) {
		rc.bad++
	}
}

func (rc *rateCheck) check(dur time.Duration) {
	t := rc.t
	t.Helper()
	want := dur.Seconds() * remexsim.NTSCFrameRate / float64(rc.every)
	rate := 0.0
	if rc.n > 1 {
		rate = float64(rc.n-1) / rc.end.Sub(rc.first).Seconds()
	}
	t.Logf("%s: %d events in %v (want about %.0f), %.2f events/s, %d gaps, %d skipped, %d with wrong data",
		rc.name, rc.n, dur, want, rate, rc.gaps, rc.skipped, rc.bad)
	if float64(rc.n) < want*0.97 || float64(rc.n) > want+2 {
		t.Errorf("%s: %d events; want about %.0f", rc.name, rc.n, want)
	}
	if math.Abs(rate-remexsim.NTSCFrameRate/float64(rc.every)) > 1.5/float64(rc.every) {
		t.Errorf("%s: %.2f events/s; want %.2f", rc.name, rate, remexsim.NTSCFrameRate/float64(rc.every))
	}
	if rc.gaps != 0 || rc.skipped != 0 || rc.bad != 0 {
		t.Errorf("%s: %d gaps in the counter, %d skipped, %d with wrong data; want none", rc.name, rc.gaps, rc.skipped, rc.bad)
	}
}

// TestRemexSim_watch60fps: counterBits 0 fires on every frame, and every
// event carries the data of its frame.
func TestRemexSim_watch60fps(t *testing.T) {
	sim, d := newSimDevice(t)
	runSimFrames(t, sim)

	const dur = 3 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()
	rc := &rateCheck{t: t, name: "counterBits 0", every: 1}
	err := d.WatchMemory(ctx, devices.MemoryWatch{
		Counter:      fxpakAddr(simCounter),
		CounterBits:  0,
		CounterPhase: 0,
		Reads: []devices.MemoryReadRequest{
			{RequestAddress: fxpakAddr(simData), Size: 0x300},
			{RequestAddress: fxpakAddr(simData + 0x300), Size: 0x100},
		},
	}, func(e devices.MemoryWatchEvent) error {
		if len(e.Responses) != 2 || len(e.Responses[0].Data) != 0x300 || len(e.Responses[1].Data) != 0x100 {
			t.Fatalf("event shape %d responses", len(e.Responses))
		}
		rc.event(e.Counter, e.Skipped, append(append([]byte(nil), e.Responses[0].Data...), e.Responses[1].Data...))
		return nil
	})
	if err != nil {
		t.Fatalf("WatchMemory: %v", err)
	}
	rc.check(dur)
	if s := sim.Stats(); s.Skips != 0 {
		t.Errorf("device skipped %d fires", s.Skips)
	}
}

// TestRemexSim_watchMemorySet60fps runs watches on a stored region set and on
// their own reads at once: every frame, every other frame and every 4th.
func TestRemexSim_watchMemorySet60fps(t *testing.T) {
	sim, d := newSimDevice(t)
	runSimFrames(t, sim)
	bg := context.Background()

	set, err := d.DefineMemorySet(bg, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: simDataLen}})
	if err != nil {
		t.Fatalf("DefineMemorySet: %v", err)
	}

	const dur = 3 * time.Second
	ctx, cancel := context.WithTimeout(bg, dur)
	defer cancel()
	var wg sync.WaitGroup
	runSet := func(rc *rateCheck, mw devices.MemorySetWatch) {
		defer wg.Done()
		err := d.WatchMemorySet(ctx, mw, func(e devices.MemorySetWatchEvent) error {
			if len(e.Data) != 1 || len(e.Data[0]) != simDataLen {
				t.Errorf("%s: event data shape %d", rc.name, len(e.Data))
			}
			rc.event(e.Counter, e.Skipped, e.Data[0])
			return nil
		})
		if err != nil {
			t.Errorf("%s: WatchMemorySet: %v", rc.name, err)
		}
	}
	run := func(rc *rateCheck, mw devices.MemoryWatch) {
		defer wg.Done()
		err := d.WatchMemory(ctx, mw, func(e devices.MemoryWatchEvent) error {
			rc.event(e.Counter, e.Skipped, e.Responses[0].Data)
			return nil
		})
		if err != nil {
			t.Errorf("%s: WatchMemory: %v", rc.name, err)
		}
	}
	checks := []*rateCheck{
		{t: t, name: "set, counterBits 0", every: 1},
		{t: t, name: "set, counterBits 1 phase 1", every: 2},
		{t: t, name: "reads, counterBits 2 phase 3", every: 4},
	}
	wg.Add(3)
	go runSet(checks[0], devices.MemorySetWatch{Counter: fxpakAddr(simCounter), MemorySetID: set.ID})
	go runSet(checks[1], devices.MemorySetWatch{Counter: fxpakAddr(simCounter), CounterBits: 1, CounterPhase: 1, MemorySetID: set.ID})
	go run(checks[2], devices.MemoryWatch{Counter: fxpakAddr(simCounter), CounterBits: 2, CounterPhase: 3,
		Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: 16}}})
	wg.Wait()
	for _, rc := range checks {
		rc.check(dur)
	}
	if checks[1].n > 0 && checks[1].last&1 != 1 || checks[2].n > 0 && checks[2].last&3 != 3 {
		t.Errorf("phases: last counters %d, %d", checks[1].last, checks[2].last)
	}
}

func wantCode(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	var coded *devices.CodedError
	if !errors.As(err, &coded) || coded.Code != code {
		t.Fatalf("%s = %v; want %v", what, err, code)
	}
	if devices.IsFatal(err) {
		t.Fatalf("%s = %v; want a non-fatal error", what, err)
	}
}

// TestRemexSim_memorySets covers the region set and watch management
// opcodes: $10-$12, $20, $30, $40-$42.
func TestRemexSim_memorySets(t *testing.T) {
	sim, d := newSimDevice(t)
	ctx := context.Background()
	sim.Update(func(mem []byte) {
		for i := range 0x1000 {
			mem[0xF50000+i] = byte(i * 3)
		}
	})

	info, err := d.RemexInfo(ctx)
	if err != nil || info.MaxMemorySets != remexsim.MaxSets || info.MaxWatches != remexsim.MaxWatchers || info.MaxWatchRegions != remexsim.RegionPool {
		t.Fatalf("RemexInfo = %+v, %v", info, err)
	}

	// define: 300 bytes split over 2 regions, and 16 bytes
	a, err := d.DefineMemorySet(ctx, []devices.MemoryReadRequest{
		{RequestAddress: fxpakAddr(0xF50010), Size: 300},
		{RequestAddress: fxpakAddr(0xF50800), Size: 16},
	})
	if err != nil || a.TotalSize != 316 || len(a.Regions) != 2 {
		t.Fatalf("DefineMemorySet = %+v, %v", a, err)
	}
	b, err := d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50900), Size: 4}})
	if err != nil || b.ID == a.ID {
		t.Fatalf("second DefineMemorySet = %+v, %v", b, err)
	}
	sets, _ := d.ListMemorySets(ctx)
	if len(sets) != 2 || sets[0].ID != a.ID || sets[1].ID != b.ID {
		t.Fatalf("ListMemorySets = %+v", sets)
	}

	// read and write by set
	rsp, err := d.ReadMemorySet(ctx, a.ID)
	if err != nil || len(rsp) != 2 || len(rsp[0]) != 300 || len(rsp[1]) != 16 {
		t.Fatalf("ReadMemorySet = %v, %v", rsp, err)
	}
	for i, x := range rsp[0] {
		if x != byte((0x10+i)*3) {
			t.Fatalf("ReadMemorySet byte %d = %02X", i, x)
		}
	}
	w0, w1 := bytes.Repeat([]byte{0xAA}, 300), bytes.Repeat([]byte{0x55}, 16)
	if err = d.WriteMemorySet(ctx, a.ID, [][]byte{w0, w1}); err != nil {
		t.Fatalf("WriteMemorySet: %v", err)
	}
	sim.Update(func(mem []byte) {
		if !bytes.Equal(mem[0xF50010:0xF50010+300], w0) || !bytes.Equal(mem[0xF50800:0xF50810], w1) {
			t.Errorf("WriteMemorySet did not write the device's memory")
		}
	})
	wantCode(t, "WriteMemorySet with a short region", d.WriteMemorySet(ctx, a.ID, [][]byte{w0, w1[:15]}), codes.InvalidArgument)
	_, err = d.ReadMemorySet(ctx, 99)
	wantCode(t, "ReadMemorySet of an unknown set", err, codes.NotFound)

	// a watch on set a: a cannot be freed or cleared while it runs
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	watchErr := make(chan error, 1)
	go func() {
		watchErr <- d.WatchMemorySet(wctx, devices.MemorySetWatch{Counter: fxpakAddr(simCounter), MemorySetID: a.ID},
			func(devices.MemorySetWatchEvent) error { return nil })
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		sets, _ = d.ListMemorySets(ctx)
		if sets[0].Watches == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watch did not start")
		}
		time.Sleep(time.Millisecond)
	}
	wantCode(t, "FreeMemorySet of a watched set", d.FreeMemorySet(ctx, a.ID), codes.FailedPrecondition)
	wantCode(t, "ClearMemorySets with a watched set", d.ClearMemorySets(ctx), codes.FailedPrecondition)
	if sets, _ = d.ListMemorySets(ctx); len(sets) != 2 {
		t.Fatalf("a failed ClearMemorySets freed sets: %+v", sets)
	}

	// $42: ClearWatches ends the stream with Aborted
	if err = d.ClearWatches(ctx); err != nil {
		t.Fatalf("ClearWatches: %v", err)
	}
	select {
	case err = <-watchErr:
		wantCode(t, "WatchMemorySet after ClearWatches", err, codes.Aborted)
	case <-time.After(3 * time.Second):
		t.Fatal("WatchMemorySet did not end after ClearWatches")
	}

	// $11 and $12
	if err = d.FreeMemorySet(ctx, b.ID); err != nil {
		t.Fatalf("FreeMemorySet: %v", err)
	}
	wantCode(t, "FreeMemorySet twice", d.FreeMemorySet(ctx, b.ID), codes.NotFound)
	if err = d.ClearMemorySets(ctx); err != nil {
		t.Fatalf("ClearMemorySets: %v", err)
	}
	if sets, _ = d.ListMemorySets(ctx); len(sets) != 0 {
		t.Fatalf("sets after ClearMemorySets: %+v", sets)
	}
	if s := sim.Stats(); s.Requests[0x12] != 1 || s.Requests[0x42] != 1 {
		t.Errorf("device saw %d $12 and %d $42; want 1 each", s.Requests[0x12], s.Requests[0x42])
	}

	// limits: 32 sets, then the region pool
	var ids []uint32
	for range remexsim.MaxSets {
		s, err := d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50000), Size: 8}})
		if err != nil {
			t.Fatalf("DefineMemorySet %d: %v", len(ids), err)
		}
		ids = append(ids, s.ID)
	}
	_, err = d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50000), Size: 8}})
	wantCode(t, "DefineMemorySet past the set limit", err, codes.ResourceExhausted)
	if err = d.ClearMemorySets(ctx); err != nil {
		t.Fatalf("ClearMemorySets: %v", err)
	}
	if _, err = d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xE00000), Size: 200 * 256}}); err != nil {
		t.Fatalf("DefineMemorySet of 200 regions: %v", err)
	}
	_, err = d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xE00000), Size: 100 * 256}})
	wantCode(t, "DefineMemorySet past the region pool", err, codes.ResourceExhausted)

	// argument checks
	_, err = d.DefineMemorySet(ctx, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0x01002C00), Size: 1}})
	wantCode(t, "DefineMemorySet in CMD space", err, codes.InvalidArgument)
	err = d.WatchMemory(ctx, devices.MemoryWatch{Counter: fxpakAddr(simCounter), CounterBits: 0, CounterPhase: 1,
		Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: 1}}}, nil)
	wantCode(t, "WatchMemory with counterBits 0 and a phase", err, codes.InvalidArgument)
	err = d.WatchMemorySet(ctx, devices.MemorySetWatch{Counter: fxpakAddr(simCounter), MemorySetID: 31}, nil)
	wantCode(t, "WatchMemorySet on an unknown set", err, codes.NotFound)
	err = d.WatchMemorySet(ctx, devices.MemorySetWatch{Counter: fxpakAddr(simCounter), CounterBits: 9, MemorySetID: 0}, nil)
	wantCode(t, "WatchMemorySet with counterBits 9", err, codes.InvalidArgument)
}

// TestRemexSim_watchSurvivesSlowConsumer: a consumer that stalls loses events,
// which are reported as skipped, and the watch carries on.
func TestRemexSim_watchSurvivesSlowConsumer(t *testing.T) {
	sim, d := newSimDevice(t)
	runSimFrames(t, sim)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	n, skipped := 0, uint32(0)
	var last uint8
	err := d.WatchMemory(ctx, devices.MemoryWatch{Counter: fxpakAddr(simCounter),
		Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: 64}}},
		func(e devices.MemoryWatchEvent) error {
			if n > 0 && e.Counter != last+1+uint8(e.Skipped) {
				t.Errorf("counter %d after %d with %d skipped", e.Counter, last, e.Skipped)
			}
			n++
			last = e.Counter
			skipped += e.Skipped
			if n == 10 {
				time.Sleep(time.Second) // about 60 frames, more than the buffer holds
			}
			return nil
		})
	if err != nil {
		t.Fatalf("WatchMemory: %v", err)
	}
	t.Logf("%d events, %d skipped", n, skipped)
	if skipped == 0 || n+int(skipped) < 100 {
		t.Errorf("%d events and %d skipped; want skips, and about 120 frames in all", n, skipped)
	}
}

// TestRemexSim_watchCountsPassedFrames: when the counter moves on by more than
// one between evaluations, the matching values it passed over are reported in
// skipped (REMEX.md section 8.4), including across the wrap from 255 to 0.
func TestRemexSim_watchCountsPassedFrames(t *testing.T) {
	sim, d := newSimDevice(t)
	sim.Update(func(mem []byte) { mem[simCounter] = 3 })

	type ev struct{ counter, skipped uint32 }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := func(bits, phase uint8, out chan<- ev) {
		err := d.WatchMemory(ctx, devices.MemoryWatch{Counter: fxpakAddr(simCounter), CounterBits: bits, CounterPhase: phase,
			Reads: []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(simData), Size: 1}}},
			func(e devices.MemoryWatchEvent) error {
				out <- ev{uint32(e.Counter), e.Skipped}
				return nil
			})
		if err != nil && ctx.Err() == nil {
			t.Errorf("WatchMemory(%d, %d): %v", bits, phase, err)
		}
	}
	every, phased := make(chan ev, 16), make(chan ev, 16)
	go watch(0, 0, every)
	go watch(2, 1, phased)
	deadline := time.Now().Add(3 * time.Second)
	for sim.Stats().Requests[0x40] < 2 {
		if time.Now().After(deadline) {
			t.Fatal("watches not registered")
		}
		time.Sleep(time.Millisecond)
	}

	// counter steps, and the events each watch should get for them
	steps := []struct {
		counter       uint8
		every, phased *ev
	}{
		{9, &ev{9, 5}, &ev{9, 1}},          // passed 4..8; 5 matches b & 3 == 1
		{10, &ev{10, 0}, nil},              // no match
		{13, &ev{13, 2}, &ev{13, 0}},       // passed 11, 12
		{253, &ev{253, 239}, &ev{253, 59}}, // passed 14..252: 17, 21, ..., 249
		{5, &ev{5, 7}, &ev{5, 1}},          // passed 254, 255, 0..4: 1
		{5, nil, nil},                      // no change
	}
	recv := func(name string, ch <-chan ev, want *ev) {
		t.Helper()
		if want == nil {
			select {
			case e := <-ch:
				t.Errorf("%s: unexpected event %+v", name, e)
			case <-time.After(50 * time.Millisecond):
			}
			return
		}
		select {
		case e := <-ch:
			if e != *want {
				t.Errorf("%s: event %+v; want %+v", name, e, *want)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: no event; want %+v", name, *want)
		}
	}
	for _, s := range steps {
		sim.Update(func(mem []byte) { mem[simCounter] = s.counter })
		recv("counterBits 0", every, s.every)
		recv("counterBits 2 phase 1", phased, s.phased)
	}
}

// TestRemexSim_watchBusyDevice: with the FXPAK Pro's read time, a set the
// device cannot read within a frame loses frames, and every lost frame is
// reported in skipped; a set that fits loses none.
func TestRemexSim_watchBusyDevice(t *testing.T) {
	sim, d := newSimDevice(t)
	sim.SetByteTime(remexsim.FXPAKProByteTime)
	runSimFrames(t, sim)
	bg := context.Background()

	for _, tc := range []struct {
		size      int
		wantSkips bool
	}{
		{4096, false}, // about 8 ms of a 16.6 ms frame
		{12288, true}, // about 25 ms: roughly every other frame
	} {
		set, err := d.DefineMemorySet(bg, []devices.MemoryReadRequest{{RequestAddress: fxpakAddr(0xF50100), Size: tc.size}})
		if err != nil {
			t.Fatalf("DefineMemorySet(%d): %v", tc.size, err)
		}
		ctx, cancel := context.WithTimeout(bg, 2*time.Second)
		n, skipped := 0, uint32(0)
		var last uint8
		err = d.WatchMemorySet(ctx, devices.MemorySetWatch{Counter: fxpakAddr(simCounter), MemorySetID: set.ID},
			func(e devices.MemorySetWatchEvent) error {
				if n > 0 && e.Counter != last+1+uint8(e.Skipped) {
					t.Errorf("%d B: counter %d after %d with %d skipped", tc.size, e.Counter, last, e.Skipped)
				}
				if n > 0 {
					skipped += e.Skipped
				}
				n++
				last = e.Counter
				return nil
			})
		cancel()
		if err != nil {
			t.Fatalf("WatchMemorySet(%d): %v", tc.size, err)
		}
		frames := n - 1 + int(skipped)
		t.Logf("%d B: %d events, %d skipped, %d frames", tc.size, n, skipped, frames)
		if frames < 100 {
			t.Errorf("%d B: %d frames in 2 s; want about 120", tc.size, frames)
		}
		if tc.wantSkips != (skipped > 0) || tc.wantSkips && n > frames*3/4 {
			t.Errorf("%d B: %d events and %d skipped; want skips: %v", tc.size, n, skipped, tc.wantSkips)
		}
		if err = d.FreeMemorySet(bg, set.ID); err != nil {
			t.Fatalf("FreeMemorySet: %v", err)
		}
	}
	if s := sim.Stats(); s.Missed == 0 {
		t.Errorf("device stats %+v: want frames missed while busy", s)
	}
}
