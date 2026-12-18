// Package authlimit rate-limits FAILED authentication attempts per
// client IP (v21.0 security P0, audit V4).
//
// Before this package, a wrong Bearer token cost one constant-time
// comparison and could be retried without bound on every surface
// (REST, MCP, node auth, enrollment, WS tickets). The limiter counts
// only presented-but-invalid credentials: a missing Authorization
// header is NOT counted (health pollers treat 401 as "alive"), a 403
// for an authenticated family principal is NOT counted, and a
// successful authentication clears the bucket.
//
// The key is the TCP peer address (RemoteAddr) — never
// X-Forwarded-For, which a client can spoof to reset its budget.
// Behind a reverse proxy / Docker gateway / NAT all clients share one
// bucket; the generous threshold plus clear-on-success keeps that
// usable, and a trusted-proxy configuration can refine it later.
//
// State is in-memory and bounded: a restart resets it and multiple
// instances do not share it. For the single ScarliHQ container that
// is an honest, documented limitation — not distributed protection.
package authlimit

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Default policy: 20 failed attempts within 5 minutes from one IP
// block further attempts for 5 minutes.
const (
	DefaultMaxFailures = 20
	DefaultWindow      = 5 * time.Minute
	DefaultBlock       = 5 * time.Minute
	DefaultMaxEntries  = 4096
)

type bucket struct {
	failures   int
	windowFrom time.Time
	blockedTo  time.Time
}

// Limiter is safe for concurrent use. The zero value is not usable;
// construct with New or NewWithClock.
type Limiter struct {
	mu          sync.Mutex
	buckets     map[string]*bucket
	maxFailures int
	window      time.Duration
	block       time.Duration
	maxEntries  int
	now         func() time.Time
}

// New returns a Limiter with the default policy.
func New() *Limiter {
	return NewWithClock(time.Now)
}

// NewWithClock returns a Limiter with the default policy and an
// injectable clock (tests).
func NewWithClock(now func() time.Time) *Limiter {
	return &Limiter{
		buckets:     make(map[string]*bucket),
		maxFailures: DefaultMaxFailures,
		window:      DefaultWindow,
		block:       DefaultBlock,
		maxEntries:  DefaultMaxEntries,
		now:         now,
	}
}

// NewCustom returns a Limiter with explicit policy values (tests and
// future operator tuning). Non-positive values fall back to defaults.
func NewCustom(maxFailures int, window, block time.Duration, now func() time.Time) *Limiter {
	l := NewWithClock(now)
	if maxFailures > 0 {
		l.maxFailures = maxFailures
	}
	if window > 0 {
		l.window = window
	}
	if block > 0 {
		l.block = block
	}
	return l
}

// Key derives the bucket key from a request's TCP peer address.
// IPv6 addresses are grouped by /64 so address rotation inside a
// prefix does not reset the budget. An unparseable RemoteAddr is used
// verbatim (still bounded by the entry cap).
func Key(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// Allow reports whether an authentication attempt from remoteAddr may
// proceed. When blocked it returns the remaining block duration for
// the Retry-After header. Allow must be checked BEFORE comparing the
// credential, otherwise a correct guess during the block would pass
// and the limit would bound nothing.
func (l *Limiter) Allow(remoteAddr string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[Key(remoteAddr)]
	if b == nil {
		return true, 0
	}
	now := l.now()
	if now.Before(b.blockedTo) {
		return false, b.blockedTo.Sub(now)
	}
	return true, 0
}

// Fail records one presented-but-invalid credential from remoteAddr.
// Reaching the threshold starts the block window.
func (l *Limiter) Fail(remoteAddr string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	key := Key(remoteAddr)
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= l.maxEntries {
			l.pruneLocked(now)
		}
		if len(l.buckets) >= l.maxEntries {
			// Still full of live buckets: refuse to grow. The caller
			// still answers 401; only the accounting is dropped.
			return
		}
		b = &bucket{windowFrom: now}
		l.buckets[key] = b
	}
	if now.Sub(b.windowFrom) >= l.window && !now.Before(b.blockedTo) {
		b.failures = 0
		b.windowFrom = now
	}
	b.failures++
	if b.failures >= l.maxFailures {
		b.blockedTo = now.Add(l.block)
	}
}

// Success clears the bucket for remoteAddr after a valid credential.
func (l *Limiter) Success(remoteAddr string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, Key(remoteAddr))
}

func (l *Limiter) pruneLocked(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.windowFrom) >= l.window && !now.Before(b.blockedTo) {
			delete(l.buckets, k)
		}
	}
}

// Reject writes the standard 429 response with Retry-After (seconds,
// rounded up, at least 1).
func Reject(w http.ResponseWriter, retryAfter time.Duration) {
	secs := int(retryAfter.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"error":"too many failed authentication attempts — retry later"}` + "\n"))
}
