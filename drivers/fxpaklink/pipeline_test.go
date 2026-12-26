package fxpaklink

import (
	"context"
	"encoding/json"
	"math/rand"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// slowLink answers memory reads after a fixed delay, like the Link, which takes about 50 ms for any request
// but handles requests that arrive together in that same time. Memory holds the low byte of each address.
func slowLink(t *testing.T, delay time.Duration) (host string, requests func() int) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	count := 0

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := ws.Upgrade(conn); err != nil {
					return
				}
				type reply struct {
					at time.Time
					op ws.OpCode
					p  []byte
				}
				replies := make(chan reply, 256)
				defer close(replies)
				go func() {
					for r := range replies {
						time.Sleep(time.Until(r.at))
						_ = wsutil.WriteServerMessage(conn, r.op, r.p)
					}
				}()
				text := func(results ...string) []byte {
					b, _ := json.Marshal(map[string][]string{"Results": results})
					return b
				}
				for {
					p, op, err := wsutil.ReadClientData(conn)
					if err != nil || op != ws.OpText {
						return
					}
					var req request
					if json.Unmarshal(p, &req) != nil {
						return
					}
					at := time.Now().Add(delay)
					switch req.Opcode {
					case "AppVersion":
						replies <- reply{at, ws.OpText, text("sd2snes-link 1.1.0")}
					case "DeviceList":
						replies <- reply{at, ws.OpText, text("SD2SNES sd2snes Mk.III")}
					case "Info":
						replies <- reply{at, ws.OpText, text("3.1", "SD2SNES", "/m3nu.bin")}
					case "GetAddress":
						mu.Lock()
						count++
						mu.Unlock()
						var data []byte
						for i := 0; i+1 < len(req.Operands); i += 2 {
							addr, _ := strconv.ParseUint(req.Operands[i], 16, 32)
							size, _ := strconv.ParseUint(req.Operands[i+1], 16, 32)
							for a := addr; a < addr+size; a++ {
								data = append(data, byte(a))
							}
						}
						replies <- reply{at, ws.OpBinary, data}
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func TestApplicationsReadingTogetherShareTheWait(t *testing.T) {
	const delay = 30 * time.Millisecond
	host, _ := slowLink(t, delay)
	d := newDriver([]string{host})
	t.Cleanup(d.DisconnectAll)
	uri := &url.URL{Scheme: driverName, Host: host}

	// connect first, so that only the reads are timed:
	if _, err := d.Device(uri).MultiReadMemory(context.Background(),
		devices.MemoryReadRequest{RequestAddress: pak(0xF50000), Size: 1}); err != nil {
		t.Fatal(err)
	}

	const apps, reads = 4, 10
	var wg sync.WaitGroup
	start := time.Now()
	for app := range apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dev := d.Device(uri)
			for i := range reads {
				addr := uint32(0xF50000 + app*0x100 + i)
				rsp, err := dev.MultiReadMemory(context.Background(),
					devices.MemoryReadRequest{RequestAddress: pak(addr), Size: 3})
				if err != nil {
					t.Error(err)
					return
				}
				if got := rsp[0].Data; got[0] != byte(addr) || got[1] != byte(addr+1) || got[2] != byte(addr+2) {
					t.Errorf("app %d read %d: got % x for $%06X", app, i, got, addr)
				}
			}
		}()
	}
	wg.Wait()

	// one after the other, the 40 reads would take 40 delays; read together, about 10 or a few more:
	if took, limit := time.Since(start), 20*delay; took > limit {
		t.Errorf("%d applications x %d reads took %v, want under %v", apps, reads, took, limit)
	}
}

func TestManyRangesAreSentWithoutWaiting(t *testing.T) {
	const delay = 30 * time.Millisecond
	host, requests := slowLink(t, delay)
	d := newDriver([]string{host})
	t.Cleanup(d.DisconnectAll)
	dev := d.Device(&url.URL{Scheme: driverName, Host: host})

	reads := make([]devices.MemoryReadRequest, 32)
	for i := range reads {
		reads[i] = devices.MemoryReadRequest{RequestAddress: pak(uint32(0xF50000 + i*0x10)), Size: 2}
	}
	if _, err := dev.MultiReadMemory(context.Background(), reads[0]); err != nil {
		t.Fatal(err)
	}
	before := requests()

	start := time.Now()
	rsp, err := dev.MultiReadMemory(context.Background(), reads...)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rsp {
		addr := byte(0x00 + i*0x10)
		if r.Data[0] != addr || r.Data[1] != addr+1 {
			t.Fatalf("range %d: got % x", i, r.Data)
		}
	}
	if n := requests() - before; n != 4 {
		t.Errorf("%d requests, want 4 of 8 ranges", n)
	}
	// 4 requests one after the other would take 4 delays:
	if limit := 2 * delay; took > limit {
		t.Errorf("32 ranges took %v, want under %v", took, limit)
	}
}

func TestSmallReadsOfSeveralApplicationsShareRequests(t *testing.T) {
	host, requests := slowLink(t, 0)
	dev := newDevice(host)
	defer dev.Close()

	dev.busy <- struct{}{} // so that all the applications wait for the same round
	var wg sync.WaitGroup
	for app := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			addr := uint32(0xF50000 + app*0x11)
			rsp, err := dev.MultiReadMemory(context.Background(),
				devices.MemoryReadRequest{RequestAddress: pak(addr), Size: 2},
				devices.MemoryReadRequest{RequestAddress: pak(addr + 5), Size: 1})
			if err != nil {
				t.Error(err)
				return
			}
			if a, b := rsp[0].Data, rsp[1].Data; a[0] != byte(addr) || a[1] != byte(addr+1) || b[0] != byte(addr+5) {
				t.Errorf("application %d got % x and % x for $%06X", app, a, b, addr)
			}
		}()
	}
	for waiting := 0; waiting < 8; time.Sleep(time.Millisecond) {
		dev.readMu.Lock()
		waiting = len(dev.readQueue)
		dev.readMu.Unlock()
	}
	dev.unlock()
	wg.Wait()

	if n := requests(); n != 2 {
		t.Errorf("16 small ranges took %d requests, want 2", n)
	}
}

func TestPack(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 2000 {
		jobs := make([]*readJob, 1+r.Intn(6))
		kept := make([][]readRequest, len(jobs)) // what the jobs were before
		addr := uint32(0)                        // different for every range, to recognize it
		for i := range jobs {
			var reqs []readRequest
			for range 1 + r.Intn(3) {
				ranges := make([]memRange, 1+r.Intn(12))
				for k := range ranges {
					size := 1 + r.Intn(maxRangeSize)
					if r.Intn(10) == 0 {
						size += maxRangeSize
					}
					addr++
					ranges[k] = memRange{addr, make([]byte, size)}
				}
				reqs = readRequests(reqs, []string{spaceSNES, spaceCMD}[r.Intn(2)], ranges)
			}
			jobs[i] = &readJob{reqs: reqs}
			for _, q := range reqs {
				q.batch = append([]memRange(nil), q.batch...)
				kept[i] = append(kept[i], q)
			}
		}

		packed := pack(jobs)

		at := map[uint32]int{} // the request each range went into
		for i, p := range packed {
			total, large := 0, false
			for _, m := range p.batch {
				at[m.addr] = i
				total += len(m.data)
				large = large || len(m.data) > maxRangeSize
			}
			if len(p.batch) > maxRanges || p.total != total {
				t.Fatalf("a request of %d ranges, %d bytes counted as %d", len(p.batch), total, p.total)
			}
			if large {
				alone := false
				for _, job := range jobs {
					for _, q := range job.reqs {
						alone = alone || reflect.DeepEqual(p, q)
					}
				}
				if !alone {
					t.Fatal("a large range was put together with those of another request")
				}
			}
		}
		if len(at) != int(addr) {
			t.Fatalf("%d ranges of %d are read", len(at), addr)
		}
		for i, job := range jobs {
			if !reflect.DeepEqual(job.reqs, kept[i]) {
				t.Fatal("a job was changed: it could not be run again alone")
			}
			last := 0
			for _, q := range job.reqs {
				where := at[q.batch[0].addr]
				if where < last {
					t.Fatal("an application's reads are out of order")
				}
				last = where
				for _, m := range q.batch {
					if at[m.addr] != where || packed[where].space != q.space {
						t.Fatal("a request was cut in two, or put in the other space")
					}
				}
			}
		}
	}
}
