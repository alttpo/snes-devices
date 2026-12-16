package fxpakpro

// devices.DeviceMemoryWatch on top of watch sessions (session.go).
//
// The device has one watch session, with up to maxWatchers watchers. Client
// watches with the same counter, counter bits and phase share one watcher,
// which reads the union of their reads: reads that overlap or touch are
// combined into one extent, and extents are cut into regions of up to 256
// bytes. Each event is cut back into every client's reads.
//
// Any change to the watches ends the session and opens a new one with the new
// layout, unless the device-side layout is unchanged (a client replaced by
// another with the same reads, say); then only the client mapping changes.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/mapping"
	"github.com/alttpo/snes-devices/protos/sni"
	"google.golang.org/grpc/codes"
)

// events buffered per watch before further ones are dropped and counted as
// skipped
const watchBuffer = 32

type watchKey struct {
	counter   uint32 // FxPakPro address: $01xxxxxx is the CMD space
	bits      uint8
	phase     uint8
	readSpace space // the space of the reads: SpaceSNES or SpaceCMD
}

func (k watchKey) less(o watchKey) bool {
	if k.counter != o.counter {
		return k.counter < o.counter
	}
	if k.bits != o.bits {
		return k.bits < o.bits
	}
	if k.phase != o.phase {
		return k.phase < o.phase
	}
	return k.readSpace < o.readSpace
}

// watchSub is one running WatchMemory.
type watchSub struct {
	key   watchKey
	reads []devices.MemoryReadResponse // addresses; Data is nil
	addrs []uint32                     // device address of each read, within key.readSpace
	sizes []int

	events  chan watchEvent
	dropped uint32 // events dropped since the last one queued; guarded by watchRegistry.mu

	done chan struct{} // closed when the watch has ended from outside
	once sync.Once
	err  error // what WatchMemory returns once done is closed
}

func (w *watchSub) fail(err error) {
	w.once.Do(func() {
		w.err = err
		close(w.done)
	})
}

type watchEvent struct {
	counter uint8
	skipped uint32
	data    [][]byte
}

// watchGroup is one device watcher: the client watches with one key.
type watchGroup struct {
	key     watchKey
	regions []region
	total   int
	subs    []groupSub
}

// groupSub says where each of a client's reads is in the group's event data.
type groupSub struct {
	sub  *watchSub
	offs []int
}

// watchLayout is what a session's $15 sets up: watcher i is groups[i].
type watchLayout struct {
	groups  []*watchGroup
	regions int
}

// sameAs reports whether l and o set up the same watchers on the device.
func (l *watchLayout) sameAs(o *watchLayout) bool {
	if l == nil || o == nil || len(l.groups) != len(o.groups) {
		return false
	}
	for i, g := range l.groups {
		h := o.groups[i]
		if g.key != h.key || !slices.Equal(g.regions, h.regions) {
			return false
		}
	}
	return true
}

// buildLayout merges subs into watchers.
func buildLayout(subs []*watchSub) *watchLayout {
	if len(subs) == 0 {
		return nil
	}
	byKey := map[watchKey]*watchGroup{}
	l := &watchLayout{}
	for _, sub := range subs {
		g := byKey[sub.key]
		if g == nil {
			g = &watchGroup{key: sub.key}
			byKey[sub.key] = g
			l.groups = append(l.groups, g)
		}
		g.subs = append(g.subs, groupSub{sub: sub})
	}
	sort.Slice(l.groups, func(i, j int) bool { return l.groups[i].key.less(l.groups[j].key) })

	type extent struct {
		start, end uint32 // [start, end)
		off        int    // where it starts in the event data
	}
	for _, g := range l.groups {
		var spans []extent
		for _, gs := range g.subs {
			for i, a := range gs.sub.addrs {
				spans = append(spans, extent{start: a, end: a + uint32(gs.sub.sizes[i])})
			}
		}
		sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })

		var exts []extent
		for _, sp := range spans {
			if n := len(exts); n > 0 && sp.start <= exts[n-1].end {
				exts[n-1].end = max(exts[n-1].end, sp.end)
				continue
			}
			exts = append(exts, sp)
		}
		for i := range exts {
			exts[i].off = g.total
			for a := exts[i].start; a < exts[i].end; a += maxRegionSize {
				g.regions = append(g.regions, region{addr: a, size: int(min(exts[i].end-a, maxRegionSize))})
			}
			g.total += int(exts[i].end - exts[i].start)
		}
		l.regions += len(g.regions)

		for k := range g.subs {
			sub := g.subs[k].sub
			offs := make([]int, len(sub.addrs))
			for i, a := range sub.addrs {
				// the last extent that starts at or before a holds the read
				e := sort.Search(len(exts), func(j int) bool { return exts[j].start > a }) - 1
				offs[i] = exts[e].off + int(a-exts[e].start)
			}
			g.subs[k].offs = offs
		}
	}
	return l
}

// watchRegistry holds the running watches of a Device. Changes are made while
// holding the operation lock; mu also guards against the session's reader,
// which dispatches events.
type watchRegistry struct {
	mu   sync.Mutex
	subs []*watchSub
	cur  *watchLayout // buildLayout(subs), nil without watches

	// active mirrors len(subs) > 0 for readers that do not hold mu
	n atomic.Int32
}

func (reg *watchRegistry) active() bool { return reg.n.Load() > 0 }

func (reg *watchRegistry) layout() *watchLayout {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.cur
}

// add registers sub, unless the watches would then need more watchers or
// regions than the device has.
func (reg *watchRegistry) add(sub *watchSub, ext extInfo) error {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	subs := append(slices.Clip(reg.subs), sub)
	l := buildLayout(subs)
	if len(l.groups) > ext.maxWatchers {
		return devices.WithCode(codes.ResourceExhausted, fmt.Errorf(
			"the device can watch %d distinct counters (address, bits and phase) at once", ext.maxWatchers))
	}
	if l.regions > ext.maxRegions {
		return devices.WithCode(codes.ResourceExhausted, fmt.Errorf(
			"the watches would read %d regions of up to 256 bytes; the device can read %d", l.regions, ext.maxRegions))
	}
	reg.subs, reg.cur = subs, l
	reg.n.Store(int32(len(subs)))
	return nil
}

// remove unregisters sub, and reports whether it was registered.
func (reg *watchRegistry) remove(sub *watchSub) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	i := slices.Index(reg.subs, sub)
	if i < 0 {
		return false
	}
	reg.subs = slices.Delete(slices.Clone(reg.subs), i, i+1)
	reg.cur = buildLayout(reg.subs)
	reg.n.Store(int32(len(reg.subs)))
	return true
}

// failAll ends every watch with err, and unregisters them all.
func (reg *watchRegistry) failAll(err error) {
	reg.mu.Lock()
	subs := reg.subs
	reg.subs, reg.cur = nil, nil
	reg.n.Store(0)
	reg.mu.Unlock()
	for _, sub := range subs {
		sub.fail(err)
	}
}

// adopt has s deliver its events through layout, which sets up the same
// watchers as the session's.
func (reg *watchRegistry) adopt(s *session, layout *watchLayout) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	s.layout.Store(layout)
}

// dispatch hands an event of watcher wid to its watches. It runs on the
// session's reader, so it never blocks: when a watch's consumer is behind, the
// event is dropped and counted as skipped in the next event that is queued.
func (reg *watchRegistry) dispatch(layout *watchLayout, wid int, counter, skipped uint8, data []byte) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	g := layout.groups[wid]
	for _, gs := range g.subs {
		sub := gs.sub
		e := watchEvent{counter: counter, skipped: uint32(skipped) + sub.dropped, data: make([][]byte, len(gs.offs))}
		for i, off := range gs.offs {
			e.data[i] = slices.Clone(data[off : off+sub.sizes[i]])
		}
		select {
		case sub.events <- e:
			sub.dropped = 0
		default:
			sub.dropped = e.skipped + 1
		}
	}
}

// newWatchSub translates and checks a watch.
func newWatchSub(mw devices.MemoryWatch) (*watchSub, error) {
	if mw.CounterBits > 8 {
		return nil, invalidArgument("counter bits %d is not between 0 and 8", mw.CounterBits)
	}
	if int(mw.CounterPhase) >= 1<<mw.CounterBits {
		return nil, invalidArgument("counter phase %d does not fit in %d bits", mw.CounterPhase, mw.CounterBits)
	}
	counter, err := mapping.TranslateAddress(mw.Counter, sni.AddressSpace_FxPakPro)
	if err != nil {
		return nil, invalidArgument("counter address: %v", err)
	}
	if _, a, ok := watchSpace(counter, 1); !ok {
		return nil, invalidArgument("counter address $%X is not in the SNES or CMD space", a)
	}
	sub := &watchSub{
		key:    watchKey{counter: counter, bits: mw.CounterBits, phase: mw.CounterPhase, readSpace: SpaceSNES},
		events: make(chan watchEvent, watchBuffer),
		done:   make(chan struct{}),
	}
	for i, r := range mw.Reads {
		addr, err := mapping.TranslateAddress(r.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, invalidArgument("read address: %v", err)
		}
		if r.Size <= 0 {
			return nil, invalidArgument("read of $%X has size %d", r.RequestAddress.Address, r.Size)
		}
		sp, a, ok := watchSpace(addr, r.Size)
		if !ok {
			return nil, invalidArgument("read of $%X+%d is not in the SNES or CMD space", r.RequestAddress.Address, r.Size)
		}
		// a device watcher reads its regions in one space
		if i > 0 && sp != sub.key.readSpace {
			return nil, invalidArgument("a watch's reads must all be in the SNES space or all in the CMD space")
		}
		sub.key.readSpace = sp
		sub.addrs = append(sub.addrs, a)
		sub.sizes = append(sub.sizes, r.Size)
		sub.reads = append(sub.reads, devices.MemoryReadResponse{
			RequestAddress: r.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				Address:       addr,
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: r.RequestAddress.MemoryMapping,
			},
		})
	}
	return sub, nil
}

// watchSpace splits an FxPakPro address ($01xxxxxx: CMD space) into the
// protocol space and the address within it, and checks that size bytes from
// it fit that space: $FFFFFF for SNES, $FFFF for CMD.
func watchSpace(addr uint32, size int) (sp space, a uint32, ok bool) {
	ss, a := splitSpace(addr)
	sp, limit := SpaceSNES, uint64(0xFFFFFF)
	if ss == spaceCMD {
		sp, limit = SpaceCMD, 0xFFFF
	}
	return sp, a, uint64(a)+uint64(size)-1 <= limit
}

func (d *Device) WatchInfo(ctx context.Context) (devices.WatchInfo, error) {
	if !d.ext.has(extCapWatch) {
		return devices.WatchInfo{}, d.unsupported("watch info")
	}
	return devices.WatchInfo{
		MaxWatchers: d.ext.maxWatchers,
		MaxRegions:  d.ext.maxRegions,
		FrameBudget: frameBudget,
	}, nil
}

func (d *Device) WatchMemory(ctx context.Context, mw devices.MemoryWatch, deliver func(devices.MemoryWatchEvent) error) error {
	if !d.ext.has(extCapWatch) {
		return d.unsupported("watch memory")
	}
	sub, err := newWatchSub(mw)
	if err != nil {
		return d.NonFatalError(err)
	}

	lctx, unlock, err := d.lockOp(ctx, "watch memory")
	if err != nil {
		return err
	}
	if err = d.watch.add(sub, d.ext); err != nil {
		unlock()
		return d.NonFatalError(err)
	}
	err = d.syncSession(lctx)
	unlock()
	if err != nil {
		d.stopWatch(sub)
		return err
	}
	defer d.stopWatch(sub)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.done:
			return sub.err
		case e := <-sub.events:
			rsp := devices.MemoryWatchEvent{
				Counter:   e.counter,
				Skipped:   e.skipped,
				Responses: make([]devices.MemoryReadResponse, len(sub.reads)),
			}
			for i, r := range sub.reads {
				r.Data = e.data[i]
				rsp.Responses[i] = r
			}
			if err := deliver(rsp); err != nil {
				return err
			}
		}
	}
}

// stopWatch unregisters sub and brings the session in line.
func (d *Device) stopWatch(sub *watchSub) {
	if d.f.closed.Load() {
		d.watch.remove(sub)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), noDataTimeout)
	defer cancel()
	ctx, unlock, err := d.lockOp(ctx, "stop watch")
	if err != nil {
		// the next operation brings the session in line
		d.watch.remove(sub)
		return
	}
	defer unlock()
	if d.watch.remove(sub) {
		if err := d.syncSession(ctx); err != nil && !errors.Is(err, errPortAbandoned) {
			log.Printf("%s: stopping a watch: %v\n", driverName, err)
		}
	}
}
