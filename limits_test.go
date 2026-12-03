package raknet

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestPingBudget(t *testing.T) {
	conf := ListenConfig{MaxPings: 3, MaxTotalPings: 5}
	b, now := newPingBudget(), time.Unix(100, 0)
	a := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1)}
	n := 0
	for range 10 {
		if b.allow(&conf, a, now) {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("%d pings allowed, want 3", n)
	}
	for range 10 {
		if b.allow(&conf, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, now) {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("%d pings allowed in all, want 5", n)
	}
	if !b.allow(&conf, a, now.Add(time.Second)) {
		t.Fatal("not allowed the next second")
	}
	if allocs := testing.AllocsPerRun(100, func() { b.allow(&conf, a, now) }); allocs != 0 {
		t.Fatalf("%v allocs", allocs)
	}
}

func TestPendingConns(t *testing.T) {
	conf := ListenConfig{MaxPending: 3, MaxPendingPerIP: 2}
	p := pendingConns{from: map[netip.Addr]int{}}
	a, b := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1)}, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2)}
	// Two places for a, then one more for b fills the server.
	for i, try := range []struct {
		from net.Addr
		want bool
	}{{a, true}, {a, true}, {a, false}, {b, true}, {b, false}} {
		if got := p.enter(&conf, try.from); got != try.want {
			t.Fatalf("try %d: entered %v, want %v", i, got, try.want)
		}
	}
	p.leave(a)
	p.leave(a)
	p.leave(b)
	if p.total != 0 || len(p.from) != 0 {
		t.Fatalf("left over: %d, %v", p.total, p.from)
	}
}

// TestNoSpoofedBlock checks that junk nobody proved to have sent blocks nobody.
func TestNoSpoofedBlock(t *testing.T) {
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	a := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 1}
	if err := l.handle([]byte{0x55, 1, 2}, a); err != nil || l.sec.blocked(a) {
		t.Fatalf("blocked: %v", err)
	}
}
