package fxpaklink

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// fakeLink imitates the usb2snes server of a Wi-Fi link: replies as documented, errors reported only by
// closing the connection with a reason.
type fakeLink struct {
	t  *testing.T
	ln net.Listener

	mu         sync.Mutex
	appVersion string
	snes, cmd  map[uint32]byte
	files      map[string][]byte
	dirs       map[string]bool
	log        []string
	conns      []net.Conn
	runExec    bool     // whether the "console" runs code placed at $2C00
	routines   [][]byte // the code the "console" was asked to run, in order
	execRuns   int
	refusePut  string              // when set, PutFile is refused with this reason
	live       int                 // connections open right now
	noCart     bool                // when set, DeviceList is empty, as while the console starts
	silent     bool                // when set, reads and device lists get no answer, as from a Link that was unplugged
	damage     func([]byte) []byte // when set, changes each file as it is written to the card
	refuseAddr string              // when set, memory requests with a range at this address are refused
	refuseGet  string              // when set, GetFile is refused with this reason
	slowGet    time.Duration       // when set, a file is sent in three parts this far apart, with a ping
	// chaos, when set, is asked about each request: to hang up before answering, to ignore it, or to wait first.
	chaos func(opcode string) (hangUp, ignore bool, wait time.Duration)
}

func (f *fakeLink) liveConnections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live
}

func newFakeLink(t *testing.T) *fakeLink {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLink{
		t: t, ln: ln, appVersion: "sd2snes-link 1.1.0b18",
		snes: map[uint32]byte{}, cmd: map[uint32]byte{},
		files: map[string][]byte{}, dirs: map[string]bool{"/": true},
		runExec: true,
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); f.dropAll() })
	return f
}

func (f *fakeLink) host() string { return f.ln.Addr().String() }

func (f *fakeLink) dropAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
	f.conns = nil
}

func (f *fakeLink) logged() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeLink) connections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fakeLink) serve(conn net.Conn) {
	defer conn.Close()
	if _, err := ws.Upgrade(conn); err != nil {
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, conn)
	f.live++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.live--
		f.mu.Unlock()
	}()

	text := func(results ...string) {
		if results == nil {
			results = []string{}
		}
		b, _ := json.Marshal(reply{Results: results})
		_ = wsutil.WriteServerMessage(conn, ws.OpText, b)
	}
	binary := func(p []byte) {
		for len(p) > 0 {
			n := min(len(p), 4096)
			_ = wsutil.WriteServerMessage(conn, ws.OpBinary, p[:n])
			p = p[n:]
		}
	}
	refuse := func(reason string) {
		_ = ws.WriteFrame(conn, ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusInternalServerError, reason)))
		// close gracefully: take what the client still sends until it hangs up.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}
	receive := func(size int) ([]byte, bool) {
		var data []byte
		for len(data) < size {
			p, op, err := wsutil.ReadClientData(conn)
			if err != nil || op != ws.OpBinary {
				return nil, false
			}
			data = append(data, p...)
		}
		return data, len(data) == size
	}

	attached := false
	for {
		p, op, err := wsutil.ReadClientData(conn)
		if err != nil || op != ws.OpText {
			return
		}
		var req request
		if err = json.Unmarshal(p, &req); err != nil {
			return
		}

		f.mu.Lock()
		f.log = append(f.log, req.Opcode+" "+req.Space+" "+strings.Join(req.Operands, " "))
		appVersion := f.appVersion
		chaos := f.chaos
		f.mu.Unlock()
		if chaos != nil {
			hangUp, ignore, wait := chaos(req.Opcode)
			time.Sleep(wait)
			if hangUp {
				return
			}
			if ignore {
				continue
			}
		}

		o := req.Operands
		num := func(i int) uint32 {
			v, err := strconv.ParseUint(o[i], 16, 32)
			if err != nil {
				f.t.Errorf("bad hex operand %q", o[i])
			}
			return uint32(v)
		}

		switch req.Opcode {
		case "AppVersion":
			text(appVersion)
		case "DeviceList":
			f.mu.Lock()
			noCart, silent := f.noCart, f.silent
			f.mu.Unlock()
			if silent {
				continue
			}
			if noCart {
				text()
			} else {
				text("SD2SNES sd2snes Mk.III")
			}
		case "Name":
		case "Attach":
			attached = true
		case "Info":
			text("3.0", "SD2SNES", "/games/test.sfc", "FEAT_MSU1")
		case "GetAddress", "PutAddress":
			f.mu.Lock()
			bad := f.refuseAddr != "" && slices.Contains(o, f.refuseAddr)
			f.mu.Unlock()
			if bad {
				refuse("bad address")
				return
			}
			if !attached {
				refuse("not attached")
				return
			}
			f.mu.Lock()
			silent := f.silent
			f.mu.Unlock()
			if silent && req.Opcode == "GetAddress" {
				continue
			}
			var total int
			for i := 0; i < len(o); i += 2 {
				total += int(num(i + 1))
			}
			var data []byte
			if req.Opcode == "PutAddress" {
				var ok bool
				if data, ok = receive(total); !ok {
					return
				}
			}
			f.mu.Lock()
			mem := f.snes
			if req.Space == spaceCMD {
				mem = f.cmd
			}
			var out []byte
			k := 0
			for i := 0; i < len(o); i += 2 {
				for a := num(i); a < num(i)+num(i+1); a++ {
					if req.Opcode == "PutAddress" {
						mem[a] = data[k]
						k++
					} else {
						out = append(out, mem[a])
					}
				}
			}
			// the "console" runs the routine and frees the buffer:
			armsHook := false
			for i := 0; i < len(o); i += 2 {
				armsHook = armsHook || num(i) == execBuffer
			}
			if req.Opcode == "PutAddress" && req.Space == spaceCMD && armsHook && f.runExec {
				f.execRuns++
				code := make([]byte, execBufferSize)
				for i := range code {
					code[i] = f.cmd[execBuffer+uint32(i)]
				}
				f.routines = append(f.routines, code)
				f.cmd[execBuffer] = 0
			}
			f.mu.Unlock()
			if req.Opcode == "GetAddress" {
				binary(out)
			}
		case "List":
			f.mu.Lock()
			ok := f.dirs[o[0]]
			prefix := strings.TrimSuffix(o[0], "/") + "/"
			var results []string
			var names []string
			for name := range f.files {
				names = append(names, name)
			}
			for name := range f.dirs {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				rest, found := strings.CutPrefix(name, prefix)
				if !found || rest == "" || strings.Contains(rest, "/") {
					continue
				}
				kind := "1"
				if f.dirs[name] {
					kind = "0"
				}
				results = append(results, kind, rest)
			}
			f.mu.Unlock()
			if !ok {
				refuse("no such directory")
				return
			}
			text(results...)
		case "MakeDir":
			f.mu.Lock()
			exists := f.dirs[o[0]]
			f.dirs[o[0]] = true
			f.mu.Unlock()
			if exists {
				// like the real Link: no reply, and the connection is closed without a reason.
				return
			}
		case "Remove":
			f.mu.Lock()
			_, ok := f.files[o[0]]
			delete(f.files, o[0])
			f.mu.Unlock()
			if !ok {
				refuse("no such file")
				return
			}
		case "Rename":
			f.mu.Lock()
			data, ok := f.files[o[0]]
			delete(f.files, o[0])
			f.files[o[0][:strings.LastIndex(o[0], "/")+1]+o[1]] = data
			f.mu.Unlock()
			if !ok {
				refuse("no such file")
				return
			}
		case "PutFile":
			f.mu.Lock()
			reason := f.refusePut
			f.mu.Unlock()
			if reason != "" {
				// hang up at once, without taking the data: what the client still sends resets the connection.
				_ = ws.WriteFrame(conn, ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusNormalClosure, reason)))
				return
			}
			data, ok := receive(int(num(1)))
			if !ok {
				return
			}
			f.mu.Lock()
			if f.damage != nil {
				data = f.damage(data)
			}
			f.files[o[0]] = data
			f.mu.Unlock()
		case "GetFile":
			f.mu.Lock()
			data, ok := f.files[o[0]]
			reason, slow := f.refuseGet, f.slowGet
			f.mu.Unlock()
			if reason != "" {
				refuse(reason)
				return
			}
			if !ok {
				refuse("no such file")
				return
			}
			text(strconv.FormatUint(uint64(len(data)), 16))
			if slow == 0 {
				binary(data)
				break
			}
			third := len(data) / 3
			for _, part := range [][]byte{data[:third], data[third : 2*third], data[2*third:]} {
				time.Sleep(slow)
				_ = ws.WriteFrame(conn, ws.NewPingFrame(nil))
				binary(part)
			}
		case "Boot", "Menu", "Reset":
		default:
			refuse("unsupported opcode")
			return
		}
	}
}

func testDevice(t *testing.T) (*fakeLink, *Driver, devices.AutoCloseableDevice) {
	f := newFakeLink(t)
	d := newDriver([]string{f.host()})
	t.Cleanup(d.DisconnectAll)
	return f, d, d.Device(&url.URL{Scheme: driverName, Host: f.host()})
}

func pak(address uint32) devices.AddressTuple {
	return devices.AddressTuple{Address: address, AddressSpace: sni.AddressSpace_FxPakPro}
}

func pattern(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + i>>8)
	}
	return p
}

func TestDetect(t *testing.T) {
	f, d, _ := testDevice(t)

	devs, err := d.Detect()
	if err != nil || len(devs) != 1 {
		t.Fatalf("Detect() = %v, %v", devs, err)
	}
	if got, want := devs[0].Uri.String(), "fxpaklink://"+f.host(); got != want {
		t.Errorf("uri = %q, want %q", got, want)
	}
	parsed, err := url.Parse(devs[0].Uri.String())
	if err != nil || parsed.Host != f.host() {
		t.Errorf("uri does not round trip: %v %v", parsed, err)
	}
}

func TestDetectRejectsSNIWithoutAskingForItsDevices(t *testing.T) {
	f, d, _ := testDevice(t)
	f.appVersion = "SNI-v0.0.99"

	devs, err := d.Detect()
	if err != nil || len(devs) != 0 {
		t.Fatalf("Detect() = %v, %v", devs, err)
	}
	for _, line := range f.logged() {
		if strings.HasPrefix(line, "DeviceList") {
			t.Fatal("DeviceList was sent to an SNI server")
		}
	}
}

func TestDetectReusesOpenConnection(t *testing.T) {
	f, d, dev := testDevice(t)
	if _, err := dev.FetchFields(context.Background(), sni.Field_DeviceName); err != nil {
		t.Fatal(err)
	}
	devs, err := d.Detect()
	if err != nil || len(devs) != 1 {
		t.Fatalf("Detect() = %v, %v", devs, err)
	}
	if n := f.connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

func TestDetectNoticesTheConsoleSoonAfterItStarts(t *testing.T) {
	f, d, _ := testDevice(t)
	f.mu.Lock()
	f.noCart = true
	f.mu.Unlock()
	if devs, _ := d.Detect(); len(devs) != 0 {
		t.Fatalf("Detect() = %v while the console is off", devs)
	}

	f.mu.Lock()
	f.noCart = false
	f.mu.Unlock()
	// applications ask again every few seconds, and give up after a few tries:
	start := time.Now()
	for time.Since(start) < 5*time.Second {
		if devs, _ := d.Detect(); len(devs) == 1 {
			if took := time.Since(start); took > 4*time.Second {
				t.Errorf("the console was found only %v after it started", took)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the console was not found")
}

func TestDialRemembersTheLinkAddress(t *testing.T) {
	f := newFakeLink(t)
	_, port, _ := net.SplitHostPort(f.host())

	// a name nothing can resolve: only a remembered address can reach the link.
	name := net.JoinHostPort("sni-test-link.invalid", port)
	rememberAddress(name, f.host())
	defer forgetAddress(name)
	c, _, err := connect(context.Background(), name)
	if err != nil {
		t.Fatalf("connect with a remembered address: %v", err)
	}
	_ = c.Close()

	// after a normal lookup the address is remembered:
	byName := net.JoinHostPort("localhost", port)
	defer forgetAddress(byName)
	if c, _, err = connect(context.Background(), byName); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if got, ok := rememberedAddress(byName); !ok || got != f.host() {
		t.Errorf("remembered %q, %v; want %q", got, ok, f.host())
	}
}

func TestDialForgetsAnAddressThatStoppedWorking(t *testing.T) {
	f := newFakeLink(t)
	_, port, _ := net.SplitHostPort(f.host())
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stale := gone.Addr().String()
	_ = gone.Close()

	// the link moved (a new address from the router): the name is looked up again.
	byName := net.JoinHostPort("localhost", port)
	rememberAddress(byName, stale)
	defer forgetAddress(byName)
	c, _, err := connect(context.Background(), byName)
	if err != nil {
		t.Fatalf("connect after the link moved: %v", err)
	}
	_ = c.Close()
	if got, _ := rememberedAddress(byName); got != f.host() {
		t.Errorf("remembered %q, want %q", got, f.host())
	}
}

func TestDetectAbsentLink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := ln.Addr().String()
	_ = ln.Close()

	devs, err := newDriver([]string{host}).Detect()
	if err != nil || len(devs) != 0 {
		t.Fatalf("Detect() = %v, %v", devs, err)
	}
}

func TestDetectDoesNotBlockOnASlowLink(t *testing.T) {
	// a server that accepts connections but never completes the handshake:
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	oldFirst, oldProbe := firstWait, probeTimeout
	firstWait, probeTimeout = 100*time.Millisecond, 500*time.Millisecond
	defer func() { firstWait, probeTimeout = oldFirst, oldProbe }()

	d := newDriver([]string{ln.Addr().String()})
	start := time.Now()
	devs, err := d.Detect()
	if err != nil || len(devs) != 0 || time.Since(start) > 400*time.Millisecond {
		t.Fatalf("Detect() = %v, %v after %v", devs, err, time.Since(start))
	}
	// let the background probe finish before the timeouts are restored (the lock orders its last read of them
	// before the restore):
	host := ln.Addr().String()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		d.mu.Lock()
		state := d.states[host]
		idle := state == nil || state.running == nil
		d.mu.Unlock()
		if idle {
			break
		}
	}
}

func TestDetectWaitsOnceForAnAbsentLink(t *testing.T) {
	// a server that accepts connections but never completes the handshake, as slow as a link that is not there:
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	oldFirst, oldAbsent, oldRefresh, oldProbe, oldMissing := firstWait, absentWait, refreshWait, probeTimeout, missingTTL
	firstWait, absentWait, refreshWait, probeTimeout, missingTTL = 400*time.Millisecond, 200*time.Millisecond, time.Hour, time.Second, 0
	d := newDriver([]string{ln.Addr().String()})
	probing := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		state := d.states[ln.Addr().String()]
		return state != nil && state.running != nil
	}
	finish := func() {
		for deadline := time.Now().Add(5 * time.Second); probing() && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
	}
	defer func() {
		finish()
		firstWait, absentWait, refreshWait, probeTimeout, missingTTL = oldFirst, oldAbsent, oldRefresh, oldProbe, oldMissing
	}()
	detect := func(what string, from, to time.Duration) {
		t.Helper()
		start := time.Now()
		devs, err := d.Detect()
		if took := time.Since(start); err != nil || len(devs) != 0 || took < from || took > to {
			t.Errorf("%s: %v, %v after %v; want it after %v to %v", what, devs, err, took, from, to)
		}
	}

	detect("the first request", 350*time.Millisecond, 700*time.Millisecond)
	detect("one that comes during the first probe", 0, 150*time.Millisecond)
	finish()
	detect("the one that starts the next probe", 150*time.Millisecond, 390*time.Millisecond)
	detect("one that comes during that probe", 0, 150*time.Millisecond)
}

func TestFetchFields(t *testing.T) {
	_, _, dev := testDevice(t)
	got, err := dev.FetchFields(context.Background(), sni.Field_DeviceName, sni.Field_DeviceVersion, sni.Field_RomFileName)
	want := []string{"sd2snes Mk.III", "3.0", "/games/test.sfc"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("FetchFields() = %q, %v; want %q", got, err, want)
	}
}

func TestReadManyRangesAcrossSpaces(t *testing.T) {
	f, _, dev := testDevice(t)
	big := pattern(10000)
	for i, b := range big {
		f.snes[uint32(0xF50000+i)] = b
	}
	f.cmd[0x2C00] = 0x42

	reads := []devices.MemoryReadRequest{
		{RequestAddress: pak(0xF50000), Size: len(big)},
		{RequestAddress: pak(0x01002C00), Size: 1},
		{RequestAddress: pak(0xF50000), Size: 0},
	}
	for i := 0; i < 12; i++ {
		reads = append(reads, devices.MemoryReadRequest{RequestAddress: pak(uint32(0xF50000 + i*100)), Size: 3})
	}
	rsp, err := dev.MultiReadMemory(context.Background(), reads...)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rsp[0].Data, big) {
		t.Error("large read differs")
	}
	if rsp[1].Data[0] != 0x42 {
		t.Errorf("CMD read = %x", rsp[1].Data)
	}
	for i := 0; i < 12; i++ {
		if !bytes.Equal(rsp[3+i].Data, big[i*100:i*100+3]) {
			t.Errorf("range %d = %x", i, rsp[3+i].Data)
		}
	}
}

func TestReadFromSnesABus(t *testing.T) {
	f, _, dev := testDevice(t)
	f.snes[0xF5F340] = 9

	rsp, err := dev.MultiReadMemory(context.Background(), devices.MemoryReadRequest{
		RequestAddress: devices.AddressTuple{
			Address: 0x7EF340, AddressSpace: sni.AddressSpace_SnesABus, MemoryMapping: sni.MemoryMapping_LoROM,
		},
		Size: 1,
	})
	if err != nil || rsp[0].Data[0] != 9 || rsp[0].DeviceAddress.Address != 0xF5F340 {
		t.Fatalf("read = %+v, %v", rsp, err)
	}
}

func TestWriteSaveRAM(t *testing.T) {
	f, _, dev := testDevice(t)
	data := pattern(3000)

	if _, err := dev.MultiWriteMemory(context.Background(), devices.MemoryWriteRequest{
		RequestAddress: pak(0xE00000), Data: data,
	}); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for i, b := range data {
		if f.snes[uint32(0xE00000+i)] != b {
			t.Fatalf("byte %d differs", i)
		}
	}
	for _, line := range f.log {
		if strings.HasPrefix(line, "PutAddress") && len(strings.Fields(line)) > 2+2*maxRanges {
			t.Errorf("too many ranges in one request: %s", line)
		}
	}
}

func TestWriteWRAMRunsCodeInsteadOfWritingTheCopy(t *testing.T) {
	f, _, dev := testDevice(t)

	if _, err := dev.MultiWriteMemory(context.Background(), devices.MemoryWriteRequest{
		RequestAddress: pak(0xF50000), Data: pattern(1200),
	}); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.execRuns < 3 {
		t.Errorf("1200 bytes should need at least 3 routines, got %d", f.execRuns)
	}
	if len(f.snes) != 0 {
		t.Error("the read-only WRAM copy was written to")
	}
}

func TestWriteWRAMNotExecuted(t *testing.T) {
	f, _, dev := testDevice(t)
	f.runExec = false
	old := execTimeout
	execTimeout = 50 * time.Millisecond
	defer func() { execTimeout = old }()

	_, err := dev.MultiWriteMemory(context.Background(), devices.MemoryWriteRequest{
		RequestAddress: pak(0xF50000), Data: []byte{1},
	})
	if err == nil {
		t.Fatal("expected an error when the console does not run the code")
	}
	if devices.IsFatal(err) {
		t.Errorf("the connection should be kept: %v", err)
	}
}

func TestWriteWRAMNotExecutedIsCancelled(t *testing.T) {
	f, _, dev := testDevice(t)
	f.runExec = false
	old := execTimeout
	execTimeout = 50 * time.Millisecond
	defer func() { execTimeout = old }()

	if _, err := dev.MultiWriteMemory(context.Background(), devices.MemoryWriteRequest{
		RequestAddress: pak(0xF50000), Data: []byte{1},
	}); err == nil {
		t.Fatal("expected an error")
	}

	// the write was reported as failed, so it must not happen later, when a game does run the hook:
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd[execBuffer] != 0 {
		t.Errorf("the copy routine is still armed at $%04X ($%02X)", execBuffer, f.cmd[execBuffer])
	}
}

func TestOneFailureDoesNotFailOtherClients(t *testing.T) {
	f, d, _ := testDevice(t)
	ctx := context.Background()
	uri := &url.URL{Scheme: driverName, Host: f.host()}
	f.mu.Lock()
	f.refusePut = "radio_active"
	f.mu.Unlock()

	// several applications share the device, as they do through SNI:
	var wg sync.WaitGroup
	var mu sync.Mutex
	var readErrors []error
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dev := d.Device(uri)
			for range 30 {
				_, err := dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0xF50010), Size: 2})
				if err != nil {
					mu.Lock()
					readErrors = append(readErrors, err)
					mu.Unlock()
				}
			}
		}()
	}
	for range 5 {
		_, err := d.Device(uri).PutFile(ctx, "/a.sfc", 1000, bytes.NewReader(pattern(1000)), nil)
		if err == nil || !strings.Contains(err.Error(), "radio_active") {
			t.Errorf("PutFile() = %v", err)
		}
	}
	wg.Wait()

	if len(readErrors) > 0 {
		t.Errorf("%d reads of other clients failed, first: %v", len(readErrors), readErrors[0])
	}
	// and no connection was left behind by a device that was dropped while in use:
	d.DisconnectAll()
	deadline := time.Now().Add(2 * time.Second)
	for f.liveConnections() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := f.liveConnections(); n > 0 {
		t.Errorf("%d connections to the link are still open", n)
	}
}

func TestApplicationsStartingTogetherShareOneConnection(t *testing.T) {
	for range 20 {
		f, d, _ := testDevice(t)
		uri := &url.URL{Scheme: driverName, Host: f.host()}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := d.Device(uri).MultiReadMemory(context.Background(),
					devices.MemoryReadRequest{RequestAddress: pak(0xF50010), Size: 2})
				if err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()

		if n := f.liveConnections(); n != 1 {
			t.Fatalf("%d connections to the link are open, want 1", n)
		}
		d.DisconnectAll()
	}
}

func TestRefusalMessageIsReadable(t *testing.T) {
	f := newFakeLink(t)
	t.Cleanup(f.dropAll)
	// the command itself, without the look that RemoveFile takes first:
	err := newDevice(f.host()).command(context.Background(), "Remove", "/missing")
	if err == nil || !strings.Contains(err.Error(), "the link refused: no such file") || strings.Contains(err.Error(), "ws closed") {
		t.Fatalf("RemoveFile() = %v", err)
	}
}

func TestFiles(t *testing.T) {
	_, _, dev := testDevice(t)
	ctx := context.Background()
	data := pattern(100_000)

	if err := dev.MakeDirectory(ctx, "/test"); err != nil {
		t.Fatal(err)
	}
	var progressed uint32
	n, err := dev.PutFile(ctx, "/test/a.sfc", uint32(len(data)), bytes.NewReader(data),
		func(current, total uint32) { progressed = current })
	if err != nil || n != uint32(len(data)) || progressed != n {
		t.Fatalf("PutFile() = %d, %v (progress %d)", n, err, progressed)
	}
	if err := dev.RenameFile(ctx, "/test/a.sfc", "b.sfc"); err != nil {
		t.Fatal(err)
	}
	entries, err := dev.ReadDirectory(ctx, "/test")
	want := []devices.DirEntry{{Name: "b.sfc", Type: sni.DirEntryType_File}}
	if err != nil || !slices.Equal(entries, want) {
		t.Fatalf("ReadDirectory() = %v, %v", entries, err)
	}
	root, err := dev.ReadDirectory(ctx, "")
	if err != nil || len(root) != 1 || root[0].Type != sni.DirEntryType_Directory {
		t.Fatalf("ReadDirectory(root) = %v, %v", root, err)
	}

	var got bytes.Buffer
	var announced uint32
	size, err := dev.GetFile(ctx, "/test/b.sfc", &got, func(s uint32) { announced = s }, nil)
	if err != nil || size != uint32(len(data)) || announced != size || !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("GetFile() = %d (announced %d), %v", size, announced, err)
	}

	for _, command := range []func() error{
		func() error { return dev.BootFile(ctx, "/test/b.sfc") },
		func() error { return dev.ResetSystem(ctx) },
		func() error { return dev.ResetToMenu(ctx) },
		func() error { return dev.RemoveFile(ctx, "/test/b.sfc") },
	} {
		if err := command(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRefusalIsReportedAndNextRequestWorks(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()

	// Remove has no reply, so the failure must still be noticed. The command itself, without the look that
	// RemoveFile takes first:
	err := newDevice(f.host()).command(ctx, "Remove", "/missing")
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("RemoveFile() = %v", err)
	}
	if _, err = dev.ReadDirectory(ctx, "/missing"); err == nil {
		t.Fatal("expected an error")
	}
	if _, err = dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}
}

func TestMakeDirectoryThatExistsDoesNotCostTheConnection(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()

	if err := dev.MakeDirectory(ctx, "/.sni"); err != nil {
		t.Fatal(err)
	}
	before := f.connections()
	for _, again := range []string{"/.sni", "/.SNI", "/.sni/"} {
		err := dev.MakeDirectory(ctx, again)
		if err == nil || !strings.Contains(err.Error(), "already exists") || devices.IsFatal(err) {
			t.Errorf("MakeDirectory(%q) = %v", again, err)
		}
	}
	// a second request on the same connection still works:
	if _, err := dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	if after := f.connections(); after != before {
		t.Errorf("the connection was lost and reopened: %d connections before, %d after", before, after)
	}
	makes := 0
	for _, line := range f.logged() {
		if strings.HasPrefix(line, "MakeDir ") {
			makes++
		}
	}
	if makes != 1 {
		t.Errorf("MakeDir was sent %d times, want 1: %q", makes, f.logged())
	}
}

func TestMoveToAnotherFolderIsRefusedWithAReason(t *testing.T) {
	f, _, dev := testDevice(t)

	for _, newName := range []string{"test/a.sfc", "/test/a.sfc", `test\a.sfc`} {
		err := dev.RenameFile(context.Background(), "/a.sfc", newName)
		if err == nil || !strings.Contains(err.Error(), "another folder") || devices.IsFatal(err) {
			t.Errorf("RenameFile(%q) = %v", newName, err)
		}
	}
	if log := f.logged(); len(log) != 0 {
		t.Errorf("the link was contacted: %q", log)
	}
}

func TestShortSourceFails(t *testing.T) {
	_, _, dev := testDevice(t)
	_, err := dev.PutFile(context.Background(), "/a", 5000, io.LimitReader(bytes.NewReader(pattern(5000)), 100), nil)
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestReadRecoversFromLostConnection(t *testing.T) {
	f, _, dev := testDevice(t)
	read := devices.MemoryReadRequest{RequestAddress: pak(0xF50000), Size: 4}

	if _, err := dev.MultiReadMemory(context.Background(), read); err != nil {
		t.Fatal(err)
	}
	f.dropAll()
	if _, err := dev.MultiReadMemory(context.Background(), read); err != nil {
		t.Fatalf("read after the link dropped: %v", err)
	}
}

func TestPutFileAfterTheLinkDroppedAnIdleConnection(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()
	old := idleProbeAfter
	idleProbeAfter = 0
	defer func() { idleProbeAfter = old }()

	if _, err := dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	f.dropAll()

	// a file cannot be sent twice from a reader, so the request must not be the one to find out:
	data := pattern(50_000)
	n, err := dev.PutFile(ctx, "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil)
	if err != nil || n != uint32(len(data)) {
		t.Fatalf("PutFile() = %d, %v", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !bytes.Equal(f.files["/a.sfc"], data) {
		t.Error("the file did not arrive intact")
	}
}

func TestPutFileRefusalCarriesTheReason(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()

	f.mu.Lock()
	f.refusePut = "the file is in use"
	f.mu.Unlock()

	// large enough that the data is still being sent when the connection is reset:
	data := pattern(4 << 20)
	_, err := dev.PutFile(ctx, "/a.sfc", uint32(len(data)), bytes.NewReader(data), nil)
	if err == nil || !strings.Contains(err.Error(), "the file is in use") {
		t.Fatalf("PutFile() error = %v, want the server's reason", err)
	}

	// and the device is still usable:
	if _, err = dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}
}

func TestBusyConnectionIsNotProbed(t *testing.T) {
	f, _, dev := testDevice(t)
	ctx := context.Background()

	f.mu.Lock()
	f.files["/x"] = []byte{1}
	f.mu.Unlock()
	if _, err := dev.ReadDirectory(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	before := len(f.logged())
	if err := dev.RemoveFile(ctx, "/x"); err != nil {
		t.Fatal(err)
	}
	// the look at the folder, the request and the Info that confirms it; the connection was used a moment ago,
	// so no extra check:
	if got := f.logged()[before:]; len(got) != 3 {
		t.Errorf("requests = %q, want 3", got)
	}
}

func TestContextEndsAStuckRequest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = ws.Upgrade(conn)
		time.Sleep(5 * time.Second)
	}()

	d := newDriver([]string{ln.Addr().String()})
	dev := d.Device(&url.URL{Scheme: driverName, Host: ln.Addr().String()})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = dev.FetchFields(ctx, sni.Field_DeviceName)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}

func TestParseHosts(t *testing.T) {
	got := parseHosts(" sd2snes.local , ws://192.168.0.5:8080/,, 192.168.0.5:8080, fe80::1")
	want := []string{"sd2snes.local:23074", "192.168.0.5:8080", "[fe80::1]:23074"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseHosts() = %q, want %q", got, want)
	}
}

func TestReadFromAVanishedLinkFailsQuickly(t *testing.T) {
	old := replyTimeout
	replyTimeout = 300 * time.Millisecond
	defer func() { replyTimeout = old }()

	f, _, dev := testDevice(t)
	ctx := context.Background()
	read := func() ([]devices.MemoryReadResponse, error) {
		return dev.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: pak(0xF50010), Size: 16})
	}
	if _, err := read(); err != nil {
		t.Fatal(err)
	}

	// the Link stops answering, as when it is unplugged: no error comes, only silence.
	f.mu.Lock()
	f.silent = true
	f.mu.Unlock()
	start := time.Now()
	_, err := read()
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("read() error = %v, want that the link did not answer", err)
	}
	// once, not again on a fresh connection, which would make the application wait twice as long:
	if took > 2*replyTimeout+200*time.Millisecond {
		t.Errorf("the read failed only after %v", took)
	}

	// and when the Link is back, reading works again:
	f.mu.Lock()
	f.silent = false
	f.mu.Unlock()
	if _, err := read(); err != nil {
		t.Fatal(err)
	}
}
