package authlimit

import (
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestLimiterBlocksAfterThresholdAndRecovers(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	l := NewCustom(3, 5*time.Minute, 5*time.Minute, clock.now)
	addr := "192.0.2.10:12345"

	for i := 0; i < 2; i++ {
		l.Fail(addr)
		if ok, _ := l.Allow(addr); !ok {
			t.Fatalf("blocked below threshold after %d failures", i+1)
		}
	}
	l.Fail(addr)
	ok, retry := l.Allow(addr)
	if ok {
		t.Fatal("not blocked at threshold")
	}
	if retry <= 0 || retry > 5*time.Minute {
		t.Fatalf("retry-after out of range: %v", retry)
	}
	// A different IP is unaffected.
	if ok, _ := l.Allow("192.0.2.11:12345"); !ok {
		t.Fatal("unrelated IP blocked")
	}
	clock.advance(5*time.Minute + time.Second)
	if ok, _ := l.Allow(addr); !ok {
		t.Fatal("still blocked after block window")
	}
}

func TestLimiterSuccessClearsBucket(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	l := NewCustom(3, 5*time.Minute, 5*time.Minute, clock.now)
	addr := "192.0.2.10:12345"
	l.Fail(addr)
	l.Fail(addr)
	l.Success(addr)
	l.Fail(addr)
	l.Fail(addr)
	if ok, _ := l.Allow(addr); !ok {
		t.Fatal("success did not clear the bucket")
	}
}

func TestLimiterWindowResetsFailures(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	l := NewCustom(3, 5*time.Minute, 5*time.Minute, clock.now)
	addr := "192.0.2.10:12345"
	l.Fail(addr)
	l.Fail(addr)
	clock.advance(6 * time.Minute)
	l.Fail(addr)
	if ok, _ := l.Allow(addr); !ok {
		t.Fatal("failures outside the window still counted")
	}
}

func TestKeyGroupsIPv6By64(t *testing.T) {
	a := Key("[2001:db8:1:2::1]:443")
	b := Key("[2001:db8:1:2:ffff::9]:443")
	if a != b {
		t.Fatalf("IPv6 /64 grouping failed: %q != %q", a, b)
	}
	if Key("192.0.2.1:80") != "192.0.2.1" {
		t.Fatal("IPv4 key wrong")
	}
}

func TestLimiterEntryCap(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	l := NewCustom(3, 5*time.Minute, 5*time.Minute, clock.now)
	l.maxEntries = 4
	for i := 0; i < 20; i++ {
		l.Fail("192.0.2." + string(rune('a'+i)) + ":80")
	}
	l.mu.Lock()
	n := len(l.buckets)
	l.mu.Unlock()
	if n > 4 {
		t.Fatalf("bucket map grew past cap: %d", n)
	}
}

func TestLimiterConcurrent(t *testing.T) {
	l := New()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				l.Fail("192.0.2.10:12345")
				_, _ = l.Allow("192.0.2.10:12345")
			}
		}()
	}
	wg.Wait()
	if ok, _ := l.Allow("192.0.2.10:12345"); ok {
		t.Fatal("concurrent failures did not block")
	}
}

func TestRejectSetsRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	Reject(rec, 90*time.Second)
	if rec.Code != 429 {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "90" {
		t.Fatalf("Retry-After = %q, want 90", got)
	}
}

func TestNilLimiterAllows(t *testing.T) {
	var l *Limiter
	if ok, _ := l.Allow("192.0.2.1:80"); !ok {
		t.Fatal("nil limiter must allow (unconfigured surfaces)")
	}
	l.Fail("192.0.2.1:80")    // must not panic
	l.Success("192.0.2.1:80") // must not panic
}
