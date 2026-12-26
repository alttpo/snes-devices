package fxpaklink

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// stalledReader never gives data until released, like an application that stopped sending a file.
type stalledReader struct{ release chan struct{} }

func (s stalledReader) Read([]byte) (int, error) { <-s.release; return 0, io.ErrUnexpectedEOF }

// stalledWriter never accepts data until released, like an application that stopped reading a file.
type stalledWriter struct{ release chan struct{} }

func (s stalledWriter) Write([]byte) (int, error) { <-s.release; return 0, io.ErrClosedPipe }

func disconnectAllTakes(d *Driver, limit time.Duration) bool {
	done := make(chan struct{})
	go func() { d.DisconnectAll(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

func TestDisconnectAllDoesNotWaitForAStalledUploadSource(t *testing.T) {
	shortTimeouts(t)
	_, d, dev := testDevice(t)
	release := make(chan struct{})
	defer close(release)
	go func() { _, _ = dev.PutFile(context.Background(), "/a.sfc", 100, stalledReader{release}, nil) }()
	time.Sleep(500 * time.Millisecond)
	if !disconnectAllTakes(d, 2*time.Second) {
		t.Error("DisconnectAll still waits for an upload whose source gives no data")
	}
}

func TestDisconnectAllDoesNotWaitForAStalledDownloadTarget(t *testing.T) {
	shortTimeouts(t)
	f, d, dev := testDevice(t)
	f.mu.Lock()
	f.files["/a.sfc"] = pattern(5000)
	f.mu.Unlock()
	release := make(chan struct{})
	defer close(release)
	go func() { _, _ = dev.GetFile(context.Background(), "/a.sfc", stalledWriter{release}, nil, nil) }()
	time.Sleep(500 * time.Millisecond)
	if !disconnectAllTakes(d, 2*time.Second) {
		t.Error("DisconnectAll still waits for a download whose target takes no data")
	}
}

func TestStalledUploadSourceEndsAfterTheIOTimeout(t *testing.T) {
	shortTimeouts(t)
	ioTimeout = 600 * time.Millisecond
	_, _, dev := testDevice(t)
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	_, err := dev.PutFile(context.Background(), "/a.sfc", 100, stalledReader{release}, nil)
	if err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
}

// A read job whose application already gave up must not stay in the queue when another round puts it back.
func TestAbandonedReadIsNotPutBack(t *testing.T) {
	link := newFakeLink(t)
	link.chaos = func(op string) (bool, bool, time.Duration) {
		if op == "GetAddress" {
			return false, false, 600 * time.Millisecond
		}
		return false, false, 0
	}
	dev := newDevice(link.host())
	defer dev.Close()

	dev.busy <- struct{}{}
	read := func(timeout time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		go func() {
			defer cancel()
			_, _ = dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0x100), Size: 4})
		}()
	}
	read(500 * time.Millisecond) // A runs the round
	time.Sleep(30 * time.Millisecond)
	read(200 * time.Millisecond) // B gives up while the round runs
	time.Sleep(30 * time.Millisecond)
	dev.unlock()
	time.Sleep(1500 * time.Millisecond)

	dev.readMu.Lock()
	n := len(dev.readQueue)
	dev.readMu.Unlock()
	if n != 0 {
		t.Errorf("%d read(s) left in the queue with nobody waiting for them", n)
	}
}

// When the Link starts to answer a command but the rest stays out, that is not "no refusal": data must not follow.
func TestHalfAnAnswerBeforeFileDataIsNotSilence(t *testing.T) {
	shortTimeouts(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var binaries atomic.Int32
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
				for {
					p, op, err := wsutil.ReadClientData(conn)
					if err != nil {
						return
					}
					if op == ws.OpBinary {
						binaries.Add(1)
						continue
					}
					s := string(p)
					switch {
					case strings.Contains(s, "AppVersion"):
						_ = wsutil.WriteServerMessage(conn, ws.OpText, []byte(`{"Results":["sd2snes-link 1.1.0b21"]}`))
					case strings.Contains(s, "DeviceList"):
						_ = wsutil.WriteServerMessage(conn, ws.OpText, []byte(`{"Results":["SD2SNES sd2snes Mk.III"]}`))
					case strings.Contains(s, "PutFile"):
						// the start of a text message of 20 bytes, of which 2 arrive:
						_, _ = conn.Write([]byte{0x81, 20, '{', '"'})
						go func() { time.Sleep(2 * time.Second); conn.Close() }()
					}
				}
			}()
		}
	}()

	dev := newDevice(ln.Addr().String())
	defer dev.Close()
	_, err = dev.PutFile(context.Background(), "/a.sfc", 3000, strings.NewReader(strings.Repeat("x", 3000)), nil)
	if err == nil {
		t.Error("the upload went on")
	}
	if n := binaries.Load(); n != 0 {
		t.Errorf("%d data frames were sent after half an answer", n)
	}
}

// A server that keeps sending pings, and never answers, must not hold a read for longer than its limit.
func TestPingsDoNotExtendTheWaitForAnAnswer(t *testing.T) {
	shortTimeouts(t)
	text := func(conn net.Conn, s string) { _ = wsutil.WriteServerMessage(conn, ws.OpText, []byte(s)) }
	host := serveHostile(t, func(conn net.Conn, op string) bool {
		switch op {
		case "AppVersion":
			text(conn, `{"Results":["sd2snes-link 1.1.0b21"]}`)
		case "DeviceList":
			text(conn, `{"Results":["SD2SNES sd2snes Mk.III"]}`)
		case "GetAddress":
			for i := 0; i < 60; i++ {
				if ws.WriteFrame(conn, ws.NewPingFrame([]byte("hi"))) != nil {
					return true
				}
				time.Sleep(50 * time.Millisecond)
			}
			return true
		}
		return false
	})
	dev := newDevice(host)
	defer dev.Close()
	start := time.Now()
	_, err := dev.MultiReadMemory(context.Background(), devices.MemoryReadRequest{RequestAddress: pak(0x1000), Size: 16})
	if err == nil || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
}

func TestDisconnectAllDoesNotWaitForAStalledSizeCallback(t *testing.T) {
	shortTimeouts(t)
	f, d, dev := testDevice(t)
	f.mu.Lock()
	f.files["/a.sfc"] = pattern(5000)
	f.mu.Unlock()
	release := make(chan struct{})
	defer close(release)
	go func() {
		_, _ = dev.GetFile(context.Background(), "/a.sfc", io.Discard, func(uint32) { <-release }, nil)
	}()
	time.Sleep(500 * time.Millisecond)
	if !disconnectAllTakes(d, 2*time.Second) {
		t.Error("DisconnectAll still waits for a download whose application does not take the file size")
	}
}
