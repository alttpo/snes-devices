package fxpaklink

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

// TestChaos uses the driver like several applications at once (trackers reading, a tool writing, a file
// transfer) while the fake Link hangs up, ignores requests and answers late at random. Whatever fails, the
// answers that do come must be right, nothing may hang, and everything must work again once the trouble stops.
// STRESS_SECONDS makes it run longer, and STRESS_SEED replays a run.
func TestChaos(t *testing.T) {
	seconds := 4
	if v, err := strconv.Atoi(os.Getenv("STRESS_SECONDS")); err == nil && v > 0 {
		seconds = v
	}
	seed := time.Now().UnixNano()
	if v, err := strconv.ParseInt(os.Getenv("STRESS_SEED"), 10, 64); err == nil {
		seed = v
	}
	t.Logf("seed %d (STRESS_SEED=%d replays it), %d s", seed, seed, seconds)

	link := newFakeLink(t)
	value := func(a uint32) byte { return byte(a*7 + 3) }
	const readBase, readSize = 0x1000, 4096
	link.mu.Lock()
	for a := uint32(readBase); a < readBase+readSize; a++ {
		link.snes[a] = value(a)
	}
	link.mu.Unlock()

	var rngMu sync.Mutex
	rng := rand.New(rand.NewSource(seed))
	roll := func() float64 { rngMu.Lock(); defer rngMu.Unlock(); return rng.Float64() }
	var troubles atomic.Int64
	link.mu.Lock()
	link.chaos = func(op string) (hangUp, ignore bool, wait time.Duration) {
		switch r := roll(); {
		case r < 0.03:
			troubles.Add(1)
			return true, false, 0
		case r < 0.04:
			troubles.Add(1)
			return false, true, 0
		case r < 0.12:
			return false, false, time.Duration(20+roll()*250) * time.Millisecond
		}
		return
	}
	link.mu.Unlock()

	goroutines := runtime.NumGoroutine()
	dev := newDevice(link.host())

	var mu sync.Mutex
	var problems []string
	problem := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(problems) < 20 {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	var done, failed atomic.Int64
	errCounts := map[string]int{}
	step := func(err error) {
		if err != nil {
			failed.Add(1)
			mu.Lock()
			errCounts[clip(err.Error(), 110)]++
			mu.Unlock()
		} else {
			done.Add(1)
		}
	}
	timeout := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 2*time.Second)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	worker := func(name string, f func(r *rand.Rand)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rngMu.Lock()
			r := rand.New(rand.NewSource(rng.Int63()))
			rngMu.Unlock()
			for {
				select {
				case <-stop:
					return
				default:
				}
				began := time.Now()
				f(r)
				if took := time.Since(began); took > 9*time.Second {
					problem("%s: one step took %v", name, took)
				}
			}
		}()
	}

	for i := range 4 { // trackers: they read small areas, several at a time
		worker("reader "+strconv.Itoa(i), func(r *rand.Rand) {
			var reqs []devices.MemoryReadRequest
			for range 1 + r.Intn(3) {
				reqs = append(reqs, devices.MemoryReadRequest{
					RequestAddress: pak(readBase + uint32(r.Intn(readSize-64))), Size: 1 + r.Intn(48)})
			}
			ctx, cancel := timeout()
			if r.Intn(8) == 0 { // an application that gives up quickly
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), time.Duration(3+r.Intn(60))*time.Millisecond)
			}
			defer cancel()
			rsp, err := dev.MultiReadMemory(ctx, reqs...)
			step(err)
			if err != nil {
				time.Sleep(5 * time.Millisecond)
				return
			}
			for i, got := range rsp {
				for k, b := range got.Data {
					if want := value(reqs[i].RequestAddress.Address + uint32(k)); b != want {
						problem("a read gave %#x at %#x, want %#x", b, reqs[i].RequestAddress.Address+uint32(k), want)
						break
					}
				}
				if len(got.Data) != reqs[i].Size {
					problem("a read of %d bytes gave %d", reqs[i].Size, len(got.Data))
				}
			}
		})
	}

	worker("save writer", func(r *rand.Rand) { // writes to the save RAM, then reads it back
		address := uint32(0xE00100)
		want := []byte{byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256))}
		ctx, cancel := timeout()
		defer cancel()
		_, err := dev.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: pak(address), Data: want})
		step(err)
		if err != nil {
			return
		}
		rsp, err := dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(address), Size: 4})
		step(err)
		if err == nil && !bytes.Equal(rsp[0].Data, want) {
			problem("save RAM holds %x after %x was written", rsp[0].Data, want)
		}
	})

	worker("WRAM writer", func(r *rand.Rand) {
		ctx, cancel := timeout()
		if r.Intn(4) == 0 { // gives up before the console has run the routine
			cancel()
			ctx, cancel = context.WithTimeout(context.Background(), time.Duration(3+r.Intn(80))*time.Millisecond)
		}
		defer cancel()
		_, err := dev.MultiWriteMemory(ctx, devices.MemoryWriteRequest{
			RequestAddress: pak(0xF50010 + uint32(r.Intn(8))), Data: []byte{byte(r.Intn(256))}})
		step(err)
	})

	worker("files", func(r *rand.Rand) {
		path := "/chaos/rom.sfc"
		data := pattern(1024 + r.Intn(150<<10))
		for i := range data {
			data[i] ^= byte(r.Intn(3))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_, err := dev.PutFile(ctx, path, uint32(len(data)), bytes.NewReader(data), nil)
		step(err)
		if err == nil {
			link.mu.Lock()
			onCard := bytes.Equal(link.files[path], data)
			link.mu.Unlock()
			if !onCard {
				problem("PutFile said the file is on the card, but the card holds something else")
			}
		}
		var back bytes.Buffer
		_, gerr := dev.GetFile(ctx, path, &back, nil, nil)
		step(gerr)
		if gerr == nil {
			link.mu.Lock()
			want := link.files[path]
			link.mu.Unlock()
			if !bytes.Equal(back.Bytes(), want) {
				problem("GetFile returned %d bytes that differ from the card's %d", back.Len(), len(want))
			}
		}
	})

	worker("lists", func(r *rand.Rand) {
		ctx, cancel := timeout()
		defer cancel()
		_, err := dev.ReadDirectory(ctx, "/")
		step(err)
		_, err = dev.FetchFields(ctx, sni.Field_DeviceName)
		step(err)
		time.Sleep(time.Duration(r.Intn(20)) * time.Millisecond)
	})

	time.Sleep(time.Duration(seconds) * time.Second)
	close(stop)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("the workers do not finish: something hangs\n%s", buf[:runtime.Stack(buf, true)])
	}

	// the trouble stops: everything must work again
	link.mu.Lock()
	link.chaos = nil
	link.mu.Unlock()
	var last error
	for range 100 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var rsp []devices.MemoryReadResponse
		rsp, last = dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(readBase), Size: 8})
		cancel()
		if last == nil {
			for k, b := range rsp[0].Data {
				if b != value(readBase+uint32(k)) {
					problem("after the trouble, a read gave %#x at %#x", b, readBase+k)
				}
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if last != nil {
		problem("the driver does not recover: %v", last)
	}
	link.mu.Lock()
	armed := link.cmd[execBuffer]
	link.mu.Unlock()
	if armed != 0 {
		problem("a routine is left armed: %#x", armed)
	}

	_ = dev.Close()
	link.dropAll()
	time.Sleep(500 * time.Millisecond)
	if live := link.liveConnections(); live != 0 {
		problem("%d connections are still open after Close", live)
	}
	if now := runtime.NumGoroutine(); now > goroutines+8 {
		buf := make([]byte, 1<<20)
		problem("goroutines: %d before, %d after\n%s", goroutines, now, buf[:runtime.Stack(buf, true)])
	}

	mu.Lock()
	for msg, n := range errCounts {
		t.Logf("%4d x %s", n, msg)
	}
	mu.Unlock()
	t.Logf("%d steps worked, %d failed, %d hang-ups or ignored requests", done.Load(), failed.Load(), troubles.Load())
	if done.Load() == 0 {
		problem("nothing worked at all")
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// Closing a device while applications are using it must end every request quickly, leave no connection open
// and no one waiting. Each round closes at another moment of the same busy mix.
func TestCloseWhileBusy(t *testing.T) {
	link := newFakeLink(t)
	link.mu.Lock()
	link.runExec = true
	link.mu.Unlock()
	goroutines := runtime.NumGoroutine()

	for round := range 25 {
		dev := newDevice(link.host())
		ctx := context.Background()
		var wg sync.WaitGroup
		start := make(chan struct{})
		use := func(f func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				f()
			}()
		}
		for range 3 {
			use(func() {
				for range 50 {
					if _, err := dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0x1000), Size: 64}); err != nil {
						return
					}
				}
			})
		}
		use(func() {
			data := pattern(200_000)
			_, _ = dev.PutFile(ctx, "/busy.sfc", uint32(len(data)), bytes.NewReader(data), nil)
		})
		use(func() {
			_, _ = dev.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: pak(0xF50010), Data: []byte{1, 2, 3, 4}})
		})
		use(func() { _, _ = dev.ReadDirectory(ctx, "/") })

		close(start)
		time.Sleep(time.Duration(round*3) * time.Millisecond)
		closed := make(chan struct{})
		go func() { _ = dev.Close(); close(closed) }()
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		for _, c := range []chan struct{}{closed, finished} {
			select {
			case <-c:
			case <-time.After(10 * time.Second):
				buf := make([]byte, 1<<20)
				t.Fatalf("round %d: Close or a request does not end\n%s", round, buf[:runtime.Stack(buf, true)])
			}
		}
		if _, err := dev.ReadDirectory(ctx, "/"); err == nil {
			t.Fatalf("round %d: a closed device still works", round)
		}
	}

	link.dropAll()
	time.Sleep(300 * time.Millisecond)
	if live := link.liveConnections(); live != 0 {
		t.Errorf("%d connections are still open", live)
	}
	if now := runtime.NumGoroutine(); now > goroutines+8 {
		buf := make([]byte, 1<<20)
		t.Errorf("goroutines: %d before, %d after\n%s", goroutines, now, buf[:runtime.Stack(buf, true)])
	}
}
