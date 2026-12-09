package main

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// clientIP returns the key that per-client limits are counted by: an IPv4 address as is,
// an IPv6 address by its /64 network. One home or one VPS usually owns a whole /64
// (2^64 addresses), so counting single IPv6 addresses would make every limit useless.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return ipKey(host)
}

func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return a.String()
	}
	return p.String()
}

// perDay keeps a small record per client key for the current UTC day and forgets everything
// at midnight. It lives in memory only: client addresses are never written to disk.
// The table is capped at maxKeys so a flood of addresses cannot eat the memory;
// once it is full, new keys are refused until the next day.
type perDay[T any] struct {
	mu      sync.Mutex
	day     string
	m       map[string]*T
	maxKeys int
	now     func() time.Time
}

func newPerDay[T any](maxKeys int) *perDay[T] {
	return &perDay[T]{m: make(map[string]*T), maxKeys: maxKeys, now: time.Now}
}

// do calls f with the record for key, creating it if needed. It returns false, without
// calling f, when the key is new and the table is full.
func (p *perDay[T]) do(key string, f func(*T)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if day := p.now().UTC().Format(time.DateOnly); day != p.day {
		p.day = day
		p.m = make(map[string]*T)
	}
	rec := p.m[key]
	if rec == nil {
		if len(p.m) >= p.maxKeys {
			return false
		}
		rec = new(T)
		p.m[key] = rec
	}
	f(rec)
	return true
}
