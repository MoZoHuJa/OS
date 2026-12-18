package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/guard"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
	"github.com/MoZoHuJa/OS/scarlihq/internal/scarlix_mode"
)

// v21.0 (audit V4): failed Bearer attempts are rate-limited per IP;
// missing headers are not counted; a correct token during the block
// is refused; success clears the bucket; other IPs are unaffected.
func TestAuthGateRateLimit(t *testing.T) {
	h := NewHandler(guard.New(), scarlix_mode.New(), profiles.New(t.TempDir()), "correct-token-value", "20.0.1")
	now := time.Unix(1_700_000_000, 0)
	h.ConfigureAuthLimiter(authlimit.NewCustom(3, 5*time.Minute, 5*time.Minute, func() time.Time { return now }))

	next := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	gate := h.auth(next)

	call := func(remoteAddr, auth string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		req.RemoteAddr = remoteAddr
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		gate(rec, req)
		return rec.Code
	}

	attacker := "192.0.2.10:12345"
	// Missing header: 401, never counted (health pollers).
	for i := 0; i < 10; i++ {
		if code := call(attacker, ""); code != http.StatusUnauthorized {
			t.Fatalf("missing header: got %d, want 401", code)
		}
	}
	// Wrong tokens count; the third failure starts the block.
	for i := 0; i < 3; i++ {
		if code := call(attacker, "Bearer wrong"); code != http.StatusUnauthorized {
			t.Fatalf("wrong token %d: got %d, want 401", i, code)
		}
	}
	if code := call(attacker, "Bearer wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("after threshold: got %d, want 429", code)
	}
	// Even the correct token is refused during the block.
	if code := call(attacker, "Bearer correct-token-value"); code != http.StatusTooManyRequests {
		t.Fatalf("correct token during block: got %d, want 429", code)
	}
	// Another IP is unaffected.
	if code := call("192.0.2.11:12345", "Bearer correct-token-value"); code != http.StatusOK {
		t.Fatalf("other IP: got %d, want 200", code)
	}
	// After the block window the correct token works again.
	now = now.Add(6 * time.Minute)
	if code := call(attacker, "Bearer correct-token-value"); code != http.StatusOK {
		t.Fatalf("after block: got %d, want 200", code)
	}
	// Success cleared the bucket: two failures do not re-block.
	call(attacker, "Bearer wrong")
	call(attacker, "Bearer wrong")
	if code := call(attacker, "Bearer correct-token-value"); code != http.StatusOK {
		t.Fatalf("success did not clear bucket: got %d, want 200", code)
	}
}
