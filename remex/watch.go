package remex

// devices.DeviceRemex for the FXPAK: region sets, memory watches, SRAM
// auto-save and SRAM sync, on top of a Remex session.
//
// The Device keeps a registry of the region sets and watchers it has created
// on the device, because every session end clears them there: a legacy
// command, BREAK or a reconnect. Entering Remex restores them (see EnsureSession
// and restore), with the same IDs.
//
// Set and watcher IDs are separate pools, as on the device. A stored ("named")
// set is made by DefineMemorySet and lives until freed; a watch that gives its
// own reads gets an anonymous set that lives as long as the watch.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/mapping"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// events buffered per watch before further ones are dropped and counted as
// skipped
const watchBuffer = 32

// a set holds at most 255 regions of up to 256 bytes
const maxSetSize = 255 * maxRegionSize

// memSet is a region set on the device.
type memSet struct {
	id      uint8
	regions []Region                     // as sent to the device: at most 256 bytes each
	reads   []devices.MemoryReadResponse // as requested: addresses, and Data sized but empty
	total   int
	named   bool
	watches int // running watches that use it; guarded by registry.mu
}

func (set *memSet) info() devices.MemorySet {
	return devices.MemorySet{
		ID:        uint32(set.id),
		Regions:   append([]devices.MemoryReadResponse(nil), set.reads...),
		TotalSize: set.total,
		Watches:   set.watches,
	}
}

// split cuts data read from the set into one response per requested read.
func (set *memSet) split(data []byte) []devices.MemoryReadResponse {
	rsp := make([]devices.MemoryReadResponse, len(set.reads))
	for i, r := range set.reads {
		r.Data = data[:min(len(r.Data), len(data))]
		data = data[len(r.Data):]
		rsp[i] = r
	}
	return rsp
}

// splitData cuts data read from the set into one slice per requested read.
func (set *memSet) splitData(data []byte) [][]byte {
	out := make([][]byte, len(set.reads))
	for i, r := range set.reads {
		out[i] = data[:min(len(r.Data), len(data))]
		data = data[len(out[i]):]
	}
	return out
}

// watch is one running WatchMemory or WatchMemorySet.
type watch struct {
	id      uint8
	set     *memSet
	counter uint32 // FXPAK address of the counter byte
	bits    uint8
	phase   uint8

	events  chan queued
	dropped uint32 // fires lost since the last event queued; guarded by registry.mu

	done chan struct{} // closed when the watch has ended from outside
	once sync.Once
	err  error // what WatchMemory returns once done is closed
}

func (w *watch) fail(err error) {
	w.once.Do(func() {
		w.err = err
		close(w.done)
	})
}

// queued is an event waiting for its WatchMemory, with the fires lost
// just before it: the device's skip count plus events dropped here.
type queued struct {
	Event
	skipped uint32
}

// registry is the Device's record of its region sets and watches. It has
// its own lock because the session's reader dispatches events through it;
// changes are also made only while holding d.lock, so that they never race a
// restore.
type registry struct {
	mu      sync.Mutex
	sets    map[uint8]*memSet
	watches map[uint8]*watch
}

// active reports whether there is anything to restore in a new session.
func (reg *registry) active() bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.sets) > 0 || len(reg.watches) > 0
}

func (reg *registry) watchList() []*watch {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	l := make([]*watch, 0, len(reg.watches))
	for _, w := range reg.watches {
		l = append(l, w)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].id < l[j].id })
	return l
}

func (reg *registry) setList(namedOnly bool) []*memSet {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	l := make([]*memSet, 0, len(reg.sets))
	for _, set := range reg.sets {
		if set.named || !namedOnly {
			l = append(l, set)
		}
	}
	sort.Slice(l, func(i, j int) bool { return l[i].id < l[j].id })
	return l
}

// namedSet looks up a stored set by the ID a client gave.
func (reg *registry) namedSet(id uint32) (*memSet, error) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if id <= 0xFF {
		if set := reg.sets[uint8(id)]; set != nil && set.named {
			return set, nil
		}
	}
	return nil, devices.WithCode(codes.NotFound, fmt.Errorf("no region set %d", id))
}

// setWatches is how many running watches use set.
func (reg *registry) setWatches(set *memSet) int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return set.watches
}

// addSet gives set the lowest free ID below maxID.
func (reg *registry) addSet(set *memSet, maxID int) error {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.sets == nil {
		reg.sets = map[uint8]*memSet{}
	}
	for id := 0; id < maxID; id++ {
		if reg.sets[uint8(id)] == nil {
			set.id = uint8(id)
			reg.sets[set.id] = set
			return nil
		}
	}
	return devices.WithCode(codes.ResourceExhausted, fmt.Errorf("all %d region sets are in use", maxID))
}

func (reg *registry) removeSet(set *memSet) {
	reg.mu.Lock()
	if reg.sets[set.id] == set {
		delete(reg.sets, set.id)
	}
	reg.mu.Unlock()
}

// addWatch gives w the lowest free ID below maxID, and counts it as a user of
// its set.
func (reg *registry) addWatch(w *watch, maxID int) error {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.watches == nil {
		reg.watches = map[uint8]*watch{}
	}
	for id := 0; id < maxID; id++ {
		if reg.watches[uint8(id)] == nil {
			w.id = uint8(id)
			reg.watches[w.id] = w
			w.set.watches++
			return nil
		}
	}
	return devices.WithCode(codes.ResourceExhausted, fmt.Errorf("all %d watches are in use", maxID))
}

// removeWatch removes w, and its set if that is anonymous. It reports whether
// w was still registered.
func (reg *registry) removeWatch(w *watch) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.watches[w.id] != w {
		return false
	}
	delete(reg.watches, w.id)
	w.set.watches--
	if !w.set.named && reg.sets[w.set.id] == w.set {
		delete(reg.sets, w.set.id)
	}
	return true
}

// dispatch hands an event to its watch. It runs on the session's reader, so
// it never blocks: when a watch's consumer is behind, the event is dropped,
// and counted as skipped in the next event that is queued.
func (reg *registry) dispatch(e Event) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	w := reg.watches[e.WatcherID]
	if w == nil {
		return
	}
	skipped := uint32(e.Skipped) + w.dropped
	select {
	case w.events <- queued{e, skipped}:
		w.dropped = 0
	default:
		w.dropped = skipped + 1
	}
}

// failAll ends every watch, for a session or device that is gone. The
// watches stay registered until their WatchMemory returns.
func (reg *registry) failAll(err error) {
	for _, w := range reg.watchList() {
		w.fail(devices.WithCode(codes.Unavailable, fmt.Errorf("watch ended: %w", err)))
	}
}

// newMemSet translates and checks the reads of a region set.
func newMemSet(reads []devices.MemoryReadRequest) (*memSet, error) {
	invalid := func(format string, a ...any) error {
		return devices.WithCode(codes.InvalidArgument, fmt.Errorf(format, a...))
	}
	if len(reads) == 0 {
		return nil, invalid("a region set needs at least one read")
	}
	set := &memSet{}
	for _, r := range reads {
		addr, err := mapping.TranslateAddress(r.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, invalid("read address: %v", err)
		}
		if r.Size <= 0 {
			return nil, invalid("read of $%X has size %d", r.RequestAddress.Address, r.Size)
		}
		if addr > 0xFFFFFF || addr+uint32(r.Size)-1 > 0xFFFFFF {
			return nil, invalid("read of $%X+%d is not in FXPAK memory (CMD space cannot be in a region set)",
				r.RequestAddress.Address, r.Size)
		}
		for off := 0; off < r.Size; off += maxRegionSize {
			set.regions = append(set.regions, Region{Addr: addr + uint32(off), Size: min(r.Size-off, maxRegionSize)})
		}
		set.total += r.Size
		set.reads = append(set.reads, devices.MemoryReadResponse{
			RequestAddress: r.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       addr,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: r.RequestAddress.MemoryMapping,
			},
			Data: make([]byte, r.Size),
		})
	}
	if len(set.regions) > 255 {
		return nil, invalid("a region set holds at most 255 regions of up to 256 bytes; this one needs %d", len(set.regions))
	}
	if set.total > maxSetSize {
		return nil, invalid("a region set holds at most %d bytes; this one has %d", maxSetSize, set.total)
	}
	return set, nil
}

// newWatch translates and checks the counter of a watch.
func newWatch(counter devices.AddressTuple, bits, phase uint8) (*watch, error) {
	invalid := func(format string, a ...any) error {
		return devices.WithCode(codes.InvalidArgument, fmt.Errorf(format, a...))
	}
	if bits > 8 {
		return nil, invalid("counter bits %d is not between 0 and 8", bits)
	}
	if int(phase) >= 1<<bits {
		return nil, invalid("counter phase %d does not fit in %d bits", phase, bits)
	}
	w := &watch{
		bits:   bits,
		phase:  phase,
		events: make(chan queued, watchBuffer),
		done:   make(chan struct{}),
	}
	var err error
	w.counter, err = mapping.TranslateAddress(counter, sni.AddressSpace_FxPakPro)
	if err != nil {
		return nil, invalid("counter address: %v", err)
	}
	if w.counter > 0xFFFFFF {
		return nil, invalid("counter address $%X is not in FXPAK memory", w.counter)
	}
	return w, nil
}

// restore re-creates the region sets, the auto-save override and every
// watch in a new session. A set or watch that cannot be restored is dropped
// (failing the watches that need it); an error that ends the session is
// returned. The caller holds d.lock.
func (d *Device) restore(ctx context.Context, s *Session) error {
	var se *StatusError
	for _, set := range d.reg.setList(false) {
		if _, err := s.DefineSet(ctx, set.id, set.regions); err != nil {
			if !errors.As(err, &se) {
				return d.requestError("restore region set", err)
			}
			log.Printf("%s: %s: restoring region set %d: %v\n", d.opts.name(), d.opts.Port, set.id, err)
			d.reg.removeSet(set)
			for _, w := range d.reg.watchList() {
				if w.set == set {
					d.reg.removeWatch(w)
					w.fail(d.requestError("restore region set", err))
				}
			}
		}
	}
	if d.st.autoSaveSet {
		if _, err := s.SetAutoSave(ctx, d.st.autoSave); err != nil && !errors.As(err, &se) {
			return d.requestError("restore auto-save", err)
		}
	}
	for _, w := range d.reg.watchList() {
		if err := s.RegisterWatcher(ctx, w.id, w.counter, w.bits, w.phase, w.set.id); err != nil {
			if !errors.As(err, &se) {
				return d.requestError("restore watch", err)
			}
			log.Printf("%s: %s: restoring watch %d: %v\n", d.opts.name(), d.opts.Port, w.id, err)
			d.reg.removeWatch(w)
			if !w.set.named {
				_ = s.FreeSet(ctx, w.set.id)
			}
			w.fail(d.requestError("restore watch", err))
		}
	}
	return nil
}

func (d *Device) RemexInfo(ctx context.Context) (info devices.RemexInfo, err error) {
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		h, err := s.HelloRequest(ctx)
		if err != nil {
			return d.requestError("remex info", err)
		}
		info = devices.RemexInfo{
			ProtocolVersion:        uint32(h.Version),
			FirmwareVersion:        h.FWVersion,
			MaxWatches:             int(h.MaxWatchers),
			MaxWatchRegions:        int(h.RegionPool),
			MaxMemorySets:          int(h.MaxSets),
			SRAMAutoSaveEnabled:    h.State&1 != 0,
			SRAMAutoSaveOverridden: h.State&2 != 0,
		}
		return nil
	})
	return
}

func (d *Device) SetSRAMAutoSave(ctx context.Context, mode sni.SRAMAutoSaveMode) (enabled, overridden bool, err error) {
	var m uint8
	switch mode {
	case sni.SRAMAutoSaveMode_SRAMAutoSaveFollowConfig:
		m = AutoSaveConfig
	case sni.SRAMAutoSaveMode_SRAMAutoSaveDisable:
		m = AutoSaveDisable
	case sni.SRAMAutoSaveMode_SRAMAutoSaveEnable:
		m = AutoSaveEnable
	default:
		return false, false, d.NonFatalError(devices.WithCode(codes.InvalidArgument, fmt.Errorf("unknown auto-save mode %v", mode)))
	}
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		state, err := s.SetAutoSave(ctx, m)
		if err != nil {
			return d.requestError("set SRAM auto-save", err)
		}
		d.st.autoSave, d.st.autoSaveSet = m, m != AutoSaveConfig
		enabled, overridden = state&1 != 0, state&2 != 0
		return nil
	})
	return
}

func (d *Device) SyncSRAM(ctx context.Context) error {
	return d.withSession(ctx, func(ctx context.Context, s *Session) error {
		return d.requestError("sync SRAM", s.SyncSRAM(ctx))
	})
}

// defineSet creates set on the device under a free ID. The caller holds d.lock.
func (d *Device) defineSet(ctx context.Context, s *Session, set *memSet) error {
	if err := d.reg.addSet(set, int(s.Hello().MaxSets)); err != nil {
		return d.NonFatalError(err)
	}
	if _, err := s.DefineSet(ctx, set.id, set.regions); err != nil {
		d.reg.removeSet(set)
		return d.requestError("define region set", err)
	}
	return nil
}

func (d *Device) DefineMemorySet(ctx context.Context, regions []devices.MemoryReadRequest) (info devices.MemorySet, err error) {
	set, err := newMemSet(regions)
	if err != nil {
		return info, d.NonFatalError(err)
	}
	set.named = true
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		return d.defineSet(ctx, s, set)
	})
	if err == nil {
		info = set.info()
	}
	return
}

func (d *Device) ListMemorySets(ctx context.Context) ([]devices.MemorySet, error) {
	sets := d.reg.setList(true)
	l := make([]devices.MemorySet, len(sets))
	d.reg.mu.Lock()
	for i, set := range sets {
		l[i] = set.info()
	}
	d.reg.mu.Unlock()
	return l, nil
}

func (d *Device) FreeMemorySet(ctx context.Context, id uint32) error {
	return d.withSession(ctx, func(ctx context.Context, s *Session) error {
		set, err := d.reg.namedSet(id)
		if err != nil {
			return d.NonFatalError(err)
		}
		if n := d.reg.setWatches(set); n > 0 {
			return d.NonFatalError(devices.WithCode(codes.FailedPrecondition,
				fmt.Errorf("region set %d is used by %d running watches", id, n)))
		}
		if err = s.FreeSet(ctx, set.id); err != nil {
			return d.requestError("free region set", err)
		}
		d.reg.removeSet(set)
		return nil
	})
}

func (d *Device) ClearMemorySets(ctx context.Context) error {
	return d.withSession(ctx, func(ctx context.Context, s *Session) error {
		named := d.reg.setList(true)
		for _, set := range named {
			if n := d.reg.setWatches(set); n > 0 {
				return d.NonFatalError(devices.WithCode(codes.FailedPrecondition,
					fmt.Errorf("region set %d is used by %d running watches", set.id, n)))
			}
		}
		if len(d.reg.watchList()) == 0 {
			// nothing else holds a set: clear them all in one request
			if err := s.ClearSets(ctx); err != nil {
				return d.requestError("clear region sets", err)
			}
			for _, set := range named {
				d.reg.removeSet(set)
			}
			return nil
		}
		// running watches have anonymous sets, which must stay
		for _, set := range named {
			if err := s.FreeSet(ctx, set.id); err != nil {
				return d.requestError("free region set", err)
			}
			d.reg.removeSet(set)
		}
		return nil
	})
}

func (d *Device) ReadMemorySet(ctx context.Context, id uint32) (rsp [][]byte, err error) {
	err = d.withSession(ctx, func(ctx context.Context, s *Session) error {
		set, err := d.reg.namedSet(id)
		if err != nil {
			return d.NonFatalError(err)
		}
		data, err := s.ReadSet(ctx, set.id)
		if err != nil {
			return d.requestError("read region set", err)
		}
		if len(data) != set.total {
			return d.FatalError(fmt.Errorf("read region set %d: got %d bytes, want %d", id, len(data), set.total))
		}
		rsp = set.splitData(data)
		return nil
	})
	return
}

func (d *Device) WriteMemorySet(ctx context.Context, id uint32, data [][]byte) error {
	return d.withSession(ctx, func(ctx context.Context, s *Session) error {
		set, err := d.reg.namedSet(id)
		if err != nil {
			return d.NonFatalError(err)
		}
		if len(data) != len(set.reads) {
			return d.NonFatalError(devices.WithCode(codes.InvalidArgument,
				fmt.Errorf("region set %d has %d regions; got data for %d", id, len(set.reads), len(data))))
		}
		all := make([]byte, 0, set.total)
		for i, r := range set.reads {
			if len(data[i]) != len(r.Data) {
				return d.NonFatalError(devices.WithCode(codes.InvalidArgument,
					fmt.Errorf("region %d of set %d is %d bytes; got %d", i, id, len(r.Data), len(data[i]))))
			}
			all = append(all, data[i]...)
		}
		return d.requestError("write region set", s.WriteSet(ctx, set.id, all))
	})
}

func (d *Device) ClearWatches(ctx context.Context) error {
	return d.withSession(ctx, func(ctx context.Context, s *Session) error {
		if err := s.ClearWatchers(ctx); err != nil {
			return d.requestError("clear watches", err)
		}
		for _, w := range d.reg.watchList() {
			d.reg.removeWatch(w)
			w.fail(devices.WithCode(codes.Aborted, errors.New("watches cleared")))
			if !w.set.named {
				if err := s.FreeSet(ctx, w.set.id); err != nil {
					return d.requestError("clear watches", err)
				}
			}
		}
		return nil
	})
}

func (d *Device) WatchMemory(ctx context.Context, mw devices.MemoryWatch, deliver func(devices.MemoryWatchEvent) error) error {
	w, err := newWatch(mw.Counter, mw.CounterBits, mw.CounterPhase)
	if err != nil {
		return d.NonFatalError(err)
	}
	if w.set, err = newMemSet(mw.Reads); err != nil {
		return d.NonFatalError(err)
	}
	return d.runWatch(ctx, w, 0, func(e queued) error {
		return deliver(devices.MemoryWatchEvent{
			Counter:   e.B,
			Skipped:   e.skipped,
			Responses: w.set.split(e.Data),
		})
	})
}

func (d *Device) WatchMemorySet(ctx context.Context, mw devices.MemorySetWatch, deliver func(devices.MemorySetWatchEvent) error) error {
	w, err := newWatch(mw.Counter, mw.CounterBits, mw.CounterPhase)
	if err != nil {
		return d.NonFatalError(err)
	}
	return d.runWatch(ctx, w, mw.MemorySetID, func(e queued) error {
		return deliver(devices.MemorySetWatchEvent{
			Counter: e.B,
			Skipped: e.skipped,
			Data:    w.set.splitData(e.Data),
		})
	})
}

// runWatch registers w on the device and delivers its events until ctx ends,
// deliver fails, or the watch is ended from outside. With w.set nil, w reads
// the stored set setID; otherwise w.set is its own anonymous set, created
// here.
func (d *Device) runWatch(ctx context.Context, w *watch, setID uint32, deliver func(queued) error) error {
	err := d.withSession(ctx, func(ctx context.Context, s *Session) (err error) {
		if w.set == nil {
			if w.set, err = d.reg.namedSet(setID); err != nil {
				return d.NonFatalError(err)
			}
		} else if err = d.defineSet(ctx, s, w.set); err != nil {
			return err
		}
		if err = d.reg.addWatch(w, int(s.Hello().MaxWatchers)); err != nil {
			if !w.set.named {
				d.reg.removeSet(w.set)
				_ = s.FreeSet(ctx, w.set.id)
			}
			return d.NonFatalError(err)
		}
		if err = s.RegisterWatcher(ctx, w.id, w.counter, w.bits, w.phase, w.set.id); err != nil {
			d.reg.removeWatch(w)
			if !w.set.named {
				_ = s.FreeSet(ctx, w.set.id)
			}
			return d.requestError("watch memory", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer d.stopWatch(w)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.done:
			return d.NonFatalError(w.err)
		case e := <-w.events:
			if err := deliver(e); err != nil {
				return err
			}
		}
	}
}

// stopWatch removes w, and its watcher and anonymous set from the device if
// the session that has them is still running.
func (d *Device) stopWatch(w *watch) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx, unlock, err := d.LockOp(ctx, "stop watch")
	if err != nil {
		d.reg.removeWatch(w)
		return
	}
	defer unlock()

	if !d.reg.removeWatch(w) {
		// already gone (ClearWatches, or a failed restore)
		return
	}
	s := d.st.session
	if s == nil || s.Err() != nil {
		return
	}
	if err := s.UnregisterWatcher(ctx, w.id); err == nil && !w.set.named {
		_ = s.FreeSet(ctx, w.set.id)
	}
}
