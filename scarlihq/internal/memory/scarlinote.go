package memory

// ScarliNote UI (v21.3 slice C): one embedded page over the Memory
// API from slices A+B. Registered from Handler.RegisterRoutes, so
// it exists only when memory is explicitly enabled — disabled, the
// page and the API both 404 (fail-closed, same as slices A+B).
//
// The page is a shell like the dashboard: served without auth, it
// holds no data; every byte of record content comes through the
// profile-gated /api/memory/* surface with the Bearer token the
// user pastes once per session (same sessionStorage key as the
// dashboard). Records are untrusted text: the page renders them
// exclusively through textContent (never innerHTML), loads no
// external resource, and is served with a restrictive CSP.

import (
	_ "embed"
	"net/http"
)

//go:embed scarlinote.html
var scarliNoteHTML []byte

func (h *Handler) scarliNote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET", http.StatusMethodNotAllowed)
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", "text/html; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache")
	// Inline script/style only (single embedded file), API calls to
	// the same origin, nothing else may load, frame or be framed.
	hdr.Set("Content-Security-Policy",
		"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; "+
			"connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	_, _ = w.Write(scarliNoteHTML)
}
