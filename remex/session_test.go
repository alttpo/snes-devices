package remex_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/remex"
	"github.com/alttpo/snes-devices/remex/remextest"
)

func enterFake(t *testing.T, p *remextest.FakePort) *remex.Session {
	t.Helper()
	s, err := remex.Enter(p, true, remex.Options{}, nil)
	if err != nil {
		t.Fatalf("remex.Enter: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Close()
		<-s.Done()
	})
	return s
}

func TestRemex_session(t *testing.T) {
	p := remextest.NewFakePort()
	for i := range 512 {
		p.Mem[0xF50000+i] = byte(i * 7)
	}
	s := enterFake(t, p)
	ctx := context.Background()

	if h := s.Hello(); h.Version != 1 || h.MaxSets != 32 || h.MaxWatchers != 16 || h.RegionPool != 256 || h.FWVersion != 0x00011102 {
		t.Fatalf("hello = %+v", h)
	}
	if p.Breaks != 1 {
		t.Errorf("breaks = %d; want 1", p.Breaks)
	}
	if _, err := s.HelloRequest(ctx); err != nil {
		t.Fatalf("HelloRequest: %v", err)
	}

	total, err := s.DefineSet(ctx, 0, []remex.Region{{0xF50010, 2}, {0xF50100, 256}})
	if err != nil || total != 258 {
		t.Fatalf("DefineSet = %d, %v", total, err)
	}
	data, err := s.ReadSet(ctx, 0)
	if err != nil {
		t.Fatalf("ReadSet: %v", err)
	}
	want := append(append([]byte(nil), p.Mem[0xF50010:0xF50012]...), p.Mem[0xF50100:0xF50200]...)
	if !bytes.Equal(data, want) {
		t.Fatalf("ReadSet data mismatch")
	}

	if err = s.WriteInline(ctx, remex.RegionWrite{0xE00000, []byte{1, 2, 3}}, remex.RegionWrite{0xE00100, []byte{4}}); err != nil {
		t.Fatalf("WriteInline: %v", err)
	}
	data, err = s.ReadInline(ctx, remex.Region{0xE00000, 3}, remex.Region{0xE00100, 1})
	if err != nil || !bytes.Equal(data, []byte{1, 2, 3, 4}) {
		t.Fatalf("ReadInline = %x, %v", data, err)
	}

	// a device error leaves the session usable
	err = s.FreeSet(ctx, 7)
	var se *remex.StatusError
	if !errors.As(err, &se) || se.Status != remex.StatusIDNotFound {
		t.Fatalf("FreeSet(7) = %v; want ID_NOT_FOUND", err)
	}
	if err = s.SyncSRAM(ctx); !errors.As(err, &se) || se.Status != remex.StatusNotAvailable {
		t.Fatalf("SyncSRAM = %v; want NOT_AVAILABLE", err)
	}
	if st, err := s.SetAutoSave(ctx, remex.AutoSaveDisable); err != nil || st != 2 {
		t.Fatalf("SetAutoSave = %d, %v", st, err)
	}

	if err = s.WriteCMD(ctx, 0x2DF0, []byte{0xA0, 0xA1}); err != nil {
		t.Fatalf("WriteCMD: %v", err)
	}
	if data, err = s.ReadCMD(ctx, 0x2DF0, 2); err != nil || !bytes.Equal(data, []byte{0xA0, 0xA1}) {
		t.Fatalf("ReadCMD = %x, %v", data, err)
	}
	if _, err = s.ReadCMD(ctx, 0x2DFF, 2); !errors.As(err, &se) || se.Status != remex.StatusBadAddress {
		t.Fatalf("ReadCMD past end = %v; want BAD_ADDRESS", err)
	}

	// client-side validation never reaches the device
	if _, err = s.ReadInline(ctx, remex.Region{0xFFFFFF, 2}); err == nil {
		t.Fatalf("ReadInline past $FFFFFF succeeded")
	}

	if err = s.ExitForTest(); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if !errors.Is(s.Err(), remex.ErrExited) {
		t.Fatalf("Err after exit = %v", s.Err())
	}
	if _, err = s.HelloRequest(ctx); !errors.Is(err, remex.ErrExited) {
		t.Fatalf("request after exit = %v; want remex.ErrExited", err)
	}
	if p.InRemex {
		t.Fatalf("fake device still in Remex after exit")
	}
}

func TestRemex_pipelinedConcurrentCallers(t *testing.T) {
	p := remextest.NewFakePort()
	for i := range 0x10000 {
		p.Mem[0xE00000+i] = byte(i ^ i>>8)
	}
	s := enterFake(t, p)

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				addr := uint32(0xE00000 + (g*997+i*31)%0xFF00)
				data, err := s.ReadInline(context.Background(), remex.Region{addr, 200})
				if err != nil {
					errs <- err
					return
				}
				if !bytes.Equal(data, p.Mem[addr:addr+200]) {
					errs <- errors.New("data mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestRemex_callerGivesUp(t *testing.T) {
	p := remextest.NewFakePort()
	s := enterFake(t, p)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.ReadInline(ctx, remex.Region{0xE00000, 16}); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %v", err)
	}
	// the abandoned response must not be matched to the next request
	p.Mem[0xE00010] = 0x5A
	data, err := s.ReadInline(context.Background(), remex.Region{0xE00010, 1})
	if err != nil || data[0] != 0x5A {
		t.Fatalf("read after abandoned read = %x, %v", data, err)
	}
}

func TestRemex_watcherEvents(t *testing.T) {
	p := remextest.NewFakePort()
	p.Mem[0xE00100] = 5
	copy(p.Mem[0xF50000:], "hello, watcher!!")
	s := enterFake(t, p)
	ctx := context.Background()

	events := make(chan remex.Event, 4)
	s.SetEventHandler(func(e remex.Event) { events <- e })

	if _, err := s.DefineSet(ctx, 1, []remex.Region{{0xF50000, 16}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWatcher(ctx, 0, 0xE00100, 2, 1, 1); err != nil {
		t.Fatal(err)
	}
	if w := p.Watchers[0]; w.BAddr != 0xE00100 || w.K != 2 || w.N != 1 || w.Set != 1 {
		t.Fatalf("fake watcher = %+v", w)
	}

	p.Fire(0)
	p.Fire(0)
	for i := range 2 {
		select {
		case e := <-events:
			if e.WatcherID != 0 || e.B != 5 || string(e.Data) != "hello, watcher!!" {
				t.Fatalf("event %d = %+v", i, e)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no event %d", i)
		}
	}

	// events interleaved with responses do not disturb request matching
	p.Fire(0)
	if _, err := s.ReadInline(ctx, remex.Region{0xF50000, 4}); err != nil {
		t.Fatal(err)
	}
	<-events

	// a gap in the out-of-band seq ends the session
	p.OOBSeq++
	p.Fire(0)
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session survived an out-of-band seq gap")
	}
}

func TestRemex_unsupportedFirmware(t *testing.T) {
	p := remextest.NewFakePort()
	p.NoRemex = true
	_, err := remex.Enter(p, true, remex.Options{}, nil)
	if !errors.Is(err, remex.ErrUnsupported) {
		t.Fatalf("remex.Enter = %v; want remex.ErrUnsupported", err)
	}
	// the legacy stream is still in step
	if len(p.Out) != 0 || len(p.In) != 0 {
		t.Fatalf("leftover bytes: in=%d out=%d", len(p.In), len(p.Out))
	}
}

func TestRemex_noHello(t *testing.T) {
	defer remex.SetHelloTimeout(200 * time.Millisecond)()

	p := remextest.NewFakePort()
	p.Silent = true
	if _, err := remex.Enter(p, true, remex.Options{}, nil); !errors.Is(err, remex.ErrNoHello) {
		t.Fatalf("remex.Enter = %v; want remex.ErrNoHello", err)
	}
}
