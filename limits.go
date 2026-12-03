package raknet

import (
	"hash/maphash"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxPings        = 100
	defaultMaxTotalPings   = 20000
	defaultMaxPending      = 1024
	defaultMaxPendingPerIP = 64
	// pingSlots is how many counters pings are spread over by address. Addresses
	// sharing one share its limit, so the table never grows.
	pingSlots = 1 << 13
)

// setLimits fills in the limits that were left out.
func (conf *ListenConfig) setLimits() {
	for _, l := range []struct {
		v *int
		d int
	}{
		{&conf.MaxPings, defaultMaxPings}, {&conf.MaxTotalPings, defaultMaxTotalPings},
		{&conf.MaxPending, defaultMaxPending}, {&conf.MaxPendingPerIP, defaultMaxPendingPerIP},
	} {
		if *l.v == 0 {
			*l.v = l.d
		}
	}
}

// limitKey is what an address is counted by: an IPv4 address, or the /64 an
// IPv6 address is in, as one host usually has all of it. It is false for
// addresses that are not limited: loopback ones, where a proxy may stand for
// many players, and those that are no UDP address.
func limitKey(addr net.Addr) (netip.Addr, bool) {
	udp, ok := addr.(*net.UDPAddr)
	if !ok || udp == nil {
		return netip.Addr{}, false
	}
	a, ok := netip.AddrFromSlice(udp.IP)
	if !ok {
		return netip.Addr{}, false
	}
	if a = a.Unmap(); a.IsLoopback() {
		return netip.Addr{}, false
	}
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			a = p.Addr()
		}
	}
	return a, true
}

// secondCount counts up to a limit each second. The second is in the high 32
// bits, the count in the low ones.
type secondCount struct{ state atomic.Uint64 }

func (c *secondCount) allow(now time.Time, limit int) bool {
	if limit < 0 {
		return true
	}
	second := uint64(uint32(now.Unix()))
	for {
		state := c.state.Load()
		if state>>32 != second {
			if c.state.CompareAndSwap(state, second<<32|1) {
				return limit > 0
			}
			continue
		}
		if uint32(state) >= uint32(limit) {
			return false
		}
		if c.state.CompareAndSwap(state, state+1) {
			return true
		}
	}
}

// pingBudget limits pings answered. It never allocates, so a flood of pings
// from made up addresses costs no memory. The seed keeps others from finding
// addresses that share a counter.
type pingBudget struct {
	seed  maphash.Seed
	total *secondCount
	slots []secondCount
}

func newPingBudget() pingBudget {
	return pingBudget{seed: maphash.MakeSeed(), total: new(secondCount), slots: make([]secondCount, pingSlots)}
}

// allow reports whether a ping from addr is answered.
func (b *pingBudget) allow(conf *ListenConfig, addr net.Addr, now time.Time) bool {
	if key, limited := limitKey(addr); limited {
		ip := key.As16()
		slot := &b.slots[maphash.Bytes(b.seed, ip[:])%pingSlots]
		if !slot.allow(now, conf.MaxPings) {
			return false
		}
	}
	return b.total.allow(now, conf.MaxTotalPings)
}

// pendingConns counts connections in their handshake.
type pendingConns struct {
	mu    sync.Mutex
	total int
	from  map[netip.Addr]int
}

// enter takes a place for a connection from addr, and reports whether there
// was one.
func (p *pendingConns) enter(conf *ListenConfig, addr net.Addr) bool {
	key, limited := limitKey(addr)
	p.mu.Lock()
	defer p.mu.Unlock()
	if conf.MaxPending >= 0 && p.total >= conf.MaxPending {
		return false
	}
	if limited && conf.MaxPendingPerIP >= 0 && p.from[key] >= conf.MaxPendingPerIP {
		return false
	}
	p.total++
	if limited {
		p.from[key]++
	}
	return true
}

// leave gives back addr's place.
func (p *pendingConns) leave(addr net.Addr) {
	key, limited := limitKey(addr)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total--
	if !limited {
		return
	}
	if p.from[key]--; p.from[key] <= 0 {
		delete(p.from, key)
	}
}
