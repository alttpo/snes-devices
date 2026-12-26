package fxpaklink

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// serveHostile starts a server that speaks websocket and then answers every request the way f says. The driver
// meets all kinds of servers on a network (another program on the port, a Link that is going wrong), and none
// of them may crash it or make it wait for good.
func serveHostile(t *testing.T, f func(conn net.Conn, opcode string) (stop bool)) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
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
					if op != ws.OpText {
						continue
					}
					var r request
					_ = json.Unmarshal(p, &r)
					if f(conn, r.Opcode) {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

func shortTimeouts(t *testing.T) {
	oldReply, oldIO, oldSync, oldDial := replyTimeout, ioTimeout, syncTimeout, dialTimeout
	oldFirst, oldRefresh, oldProbe := firstWait, refreshWait, probeTimeout
	replyTimeout, ioTimeout, syncTimeout, dialTimeout = 400*time.Millisecond, 800*time.Millisecond, 800*time.Millisecond, 2*time.Second
	firstWait, refreshWait, probeTimeout = time.Second, 200*time.Millisecond, 3*time.Second
	t.Cleanup(func() {
		replyTimeout, ioTimeout, syncTimeout, dialTimeout = oldReply, oldIO, oldSync, oldDial
		firstWait, refreshWait, probeTimeout = oldFirst, oldRefresh, oldProbe
	})
}

func TestHostileServers(t *testing.T) {
	shortTimeouts(t)
	text := func(conn net.Conn, s string) { _ = wsutil.WriteServerMessage(conn, ws.OpText, []byte(s)) }

	servers := []struct {
		name string
		do   func(conn net.Conn, opcode string) (stop bool)
	}{
		{"binary instead of text", func(conn net.Conn, _ string) bool {
			_ = wsutil.WriteServerMessage(conn, ws.OpBinary, []byte("garbage"))
			return false
		}},
		{"text that is not JSON", func(conn net.Conn, _ string) bool { text(conn, "not json at all"); return false }},
		{"JSON of the wrong shape", func(conn net.Conn, _ string) bool { text(conn, `{"Results":[1,2,3]}`); return false }},
		{"JSON without results", func(conn net.Conn, _ string) bool { text(conn, `{}`); return false }},
		{"null results", func(conn net.Conn, _ string) bool { text(conn, `{"Results":null}`); return false }},
		{"a message far too large", func(conn net.Conn, _ string) bool {
			_ = wsutil.WriteServerMessage(conn, ws.OpText, bytes.Repeat([]byte("x"), 3<<20))
			return false
		}},
		{"endless fragments", func(conn net.Conn, _ string) bool {
			for i := 0; i < 40; i++ {
				fin := i == 39
				fr := ws.NewFrame(ws.OpContinuation, fin, bytes.Repeat([]byte("y"), 100<<10))
				if i == 0 {
					fr.Header.OpCode = ws.OpText
				}
				if ws.WriteFrame(conn, fr) != nil {
					return true
				}
			}
			return false
		}},
		{"pings and no answer", func(conn net.Conn, _ string) bool {
			for i := 0; i < 20; i++ {
				if ws.WriteFrame(conn, ws.NewPingFrame([]byte("hi"))) != nil {
					return true
				}
				time.Sleep(100 * time.Millisecond)
			}
			return false
		}},
		{"close without a reason", func(conn net.Conn, _ string) bool {
			_ = ws.WriteFrame(conn, ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusNormalClosure, "")))
			return true
		}},
		{"close with a very long reason", func(conn net.Conn, _ string) bool {
			_ = ws.WriteFrame(conn, ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusNormalClosure, strings.Repeat("r", 120))))
			return true
		}},
		{"hang up at once", func(net.Conn, string) bool { return true }},
		{"one byte at a time", func(conn net.Conn, _ string) bool {
			b := []byte{0x81, 0x0c}
			b = append(b, []byte(`{"Results":[]`)...)
			for _, x := range b {
				if _, err := conn.Write([]byte{x}); err != nil {
					return true
				}
				time.Sleep(150 * time.Millisecond)
			}
			return false
		}},
		{"a frame that promises more than it sends", func(conn net.Conn, _ string) bool {
			_, _ = conn.Write([]byte{0x82, 0x7f, 0, 0, 0, 0, 0, 0x10, 0, 0}) // binary, 1 MiB, nothing follows
			time.Sleep(3 * time.Second)
			return true
		}},
		{"reserved bits and a bad opcode", func(conn net.Conn, _ string) bool {
			_, _ = conn.Write([]byte{0xf3, 0x02, 'h', 'i'})
			return false
		}},
		{"a Link that answers memory reads with the wrong amount", func(conn net.Conn, opcode string) bool {
			switch opcode {
			case "AppVersion":
				text(conn, `{"Results":["sd2snes-link 1.1.0b21"]}`)
			case "DeviceList":
				text(conn, `{"Results":["SD2SNES sd2snes Mk.III"]}`)
			case "GetAddress":
				_ = wsutil.WriteServerMessage(conn, ws.OpBinary, bytes.Repeat([]byte{1}, 100000))
			case "Info":
				text(conn, `{"Results":["3.0","SD2SNES","/x.sfc"]}`)
			}
			return false
		}},
		{"a Link that answers memory reads with text", func(conn net.Conn, opcode string) bool {
			switch opcode {
			case "AppVersion":
				text(conn, `{"Results":["sd2snes-link 1.1.0b21"]}`)
			case "DeviceList":
				text(conn, `{"Results":["SD2SNES sd2snes Mk.III"]}`)
			case "GetAddress", "GetFile", "List":
				text(conn, `{"Results":["zz"]}`)
			case "Info":
				text(conn, `{"Results":["3.0","SD2SNES","/x.sfc"]}`)
			}
			return false
		}},
		{"a Link that announces a huge file and sends little", func(conn net.Conn, opcode string) bool {
			switch opcode {
			case "AppVersion":
				text(conn, `{"Results":["sd2snes-link 1.1.0b21"]}`)
			case "DeviceList":
				text(conn, `{"Results":["SD2SNES sd2snes Mk.III"]}`)
			case "GetFile":
				text(conn, `{"Results":["ffffffff"]}`)
				_ = wsutil.WriteServerMessage(conn, ws.OpBinary, []byte("short"))
			case "Info":
				text(conn, `{"Results":["3.0","SD2SNES","/x.sfc"]}`)
			}
			return false
		}},
		{"a list of odd length", func(conn net.Conn, opcode string) bool {
			switch opcode {
			case "AppVersion":
				text(conn, `{"Results":["sd2snes-link 1.1.0b21"]}`)
			case "DeviceList":
				text(conn, `{"Results":["SD2SNES sd2snes Mk.III"]}`)
			case "List":
				text(conn, `{"Results":["1"]}`)
			}
			return false
		}},
	}

	before := runtime.NumGoroutine()
	// they spend their time waiting, so all of them run together:
	t.Run("servers", func(t *testing.T) {
		for _, c := range servers {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				host := serveHostile(t, c.do)
				start := time.Now()

				// every kind of request, each bounded; none may panic or hang
				dev := newDevice(host)
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				_, _ = dev.FetchFields(ctx, sni.Field_DeviceName)
				_, _ = dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0x1000), Size: 64})
				_, _ = dev.ReadDirectory(ctx, "/")
				_, _ = dev.GetFile(ctx, "/x.sfc", &bytes.Buffer{}, nil, nil)
				_, _ = dev.PutFile(ctx, "/x.sfc", 10, bytes.NewReader(pattern(10)), nil)
				_, _ = dev.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: pak(0xF50010), Data: []byte{1}})
				_ = dev.ResetSystem(ctx)
				_ = dev.Close()

				d := newDriver([]string{host})
				_, _ = d.Detect()
				d.DisconnectAll()

				if took := time.Since(start); took > 25*time.Second {
					t.Errorf("took %v", took)
				}
			})
		}
	})

	// nothing may go on in the background, once the last probes are over:
	var now int
	for range 50 {
		if now = runtime.NumGoroutine(); now <= before+6 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	buf := make([]byte, 1<<20)
	t.Errorf("goroutines: %d before, %d after\n%s", before, now, buf[:runtime.Stack(buf, true)])
}
