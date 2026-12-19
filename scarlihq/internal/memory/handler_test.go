package memory

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

func TestHandlerProfileGated(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"hugo", "mon"} {
		body := "name: " + name + "\nrole: family\n"
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mgr := profiles.New(dir)
	auth, err := profiles.NewAuthenticator(nil, "household-token-0123456789abcdef", mgr)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := profiles.NewTokenIndex(map[string]string{"hugo": "hugo-token-0123456789abcdef", "mon": "mon-token-0123456789abcdef"}, "household-token-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.SetTokenIndex(idx); err != nil {
		t.Fatal(err)
	}
	svc, _, _ := newSvc(t)
	h := &Handler{Svc: svc, Auth: auth}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	post := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/memory/records", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	// No token: refused.
	req := httptest.NewRequest(http.MethodGet, "/api/memory/records", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list: %d", rec.Code)
	}
	// Hugo writes into his own scope.
	rec = post("hugo-token-0123456789abcdef", `{"kind":"note","title":"t","content":"hugo fact","source":"test"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("hugo write: %d %s", rec.Code, rec.Body)
	}
	// Hugo cannot write into mon's scope.
	rec = post("hugo-token-0123456789abcdef", `{"profile":"mon","kind":"note","title":"t","content":"x","source":"test"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign scope write: %d", rec.Code)
	}
	// Mon's list does not contain hugo's record.
	req = httptest.NewRequest(http.MethodGet, "/api/memory/records", nil)
	req.Header.Set("Authorization", "Bearer mon-token-0123456789abcdef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out struct {
		Records []*Record `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Records) != 0 {
		t.Fatalf("mon list leaked: %v %+v", err, out.Records)
	}
}
