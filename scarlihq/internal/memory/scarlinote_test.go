package memory

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The page exists only through RegisterRoutes (memory opt-in);
// an unregistered mux — memory disabled — answers 404.
func TestScarliNoteRouteGating(t *testing.T) {
	off := httptest.NewRecorder()
	http.NewServeMux().ServeHTTP(off, httptest.NewRequest(http.MethodGet, "/scarlinote", nil))
	if off.Code != http.StatusNotFound {
		t.Fatalf("disabled memory: /scarlinote = %d, want 404", off.Code)
	}

	mux := http.NewServeMux()
	(&Handler{}).RegisterRoutes(mux)
	on := httptest.NewRecorder()
	mux.ServeHTTP(on, httptest.NewRequest(http.MethodGet, "/scarlinote", nil))
	if on.Code != http.StatusOK {
		t.Fatalf("enabled memory: /scarlinote = %d, want 200", on.Code)
	}
	if ct := on.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	csp := on.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP %q missing %q", csp, want)
		}
	}
	if on.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("nosniff header missing")
	}

	post := httptest.NewRecorder()
	mux.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/scarlinote", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /scarlinote = %d, want 405", post.Code)
	}
}

// Records are untrusted text. The page must render them only via
// textContent and load nothing external — assert the shipped bytes,
// so a future edit cannot quietly reintroduce an XSS sink.
func TestScarliNoteNoXSSSinkNoExternal(t *testing.T) {
	page := string(scarliNoteHTML)
	for _, banned := range []string{
		"innerHTML", "outerHTML", "document.write", "insertAdjacentHTML",
		"eval(", "src=\"http", "href=\"http", "src='http", "href='http",
		"//cdn", "@import",
	} {
		if strings.Contains(page, banned) {
			t.Fatalf("scarlinote.html contains banned pattern %q", banned)
		}
	}
	for _, want := range []string{
		"textContent", "/api/memory/records", "/api/memory/recall",
		"/api/memory/approve", "/api/memory/forget", "/api/memory/export",
		"scarlihq_token",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("scarlinote.html missing %q", want)
		}
	}
}
