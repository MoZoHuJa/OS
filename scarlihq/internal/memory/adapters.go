package memory

// Adapters behind the slice A interfaces. None of these run by
// default: Qdrant and qmd are external tools the operator wires
// explicitly (decision 10B), embeddings go through the own gateway
// so budget/audit/per-profile keys apply to memory too.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// localOnlyURL accepts http URLs on loopback or a single-label
// service name (the compose network) — memory traffic never leaves
// the house, and a cloud URL in config is a named refusal.
func localOnlyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, fmt.Errorf("memory: %q is not an http URL", raw)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return nil, fmt.Errorf("memory: %q is not loopback — memory backends stay in the house", raw)
		}
		return u, nil
	}
	if strings.Contains(host, ".") && host != "localhost" {
		return nil, fmt.Errorf("memory: %q is not a local service name — memory backends stay in the house", raw)
	}
	return u, nil
}

func localClient() *http.Client {
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// --- Qdrant adapter --------------------------------------------------------

// QdrantIndex is a minimal Qdrant REST client. The collection must
// exist (created by the operator/deploy slice); payload carries
// profile/kind/status so Qdrant-side filters can narrow, while
// ScarliHQ re-checks visibility against the vault regardless.
type QdrantIndex struct {
	Base       string // http://qdrant:6333
	Collection string
	Client     *http.Client
}

func NewQdrantIndex(base, collection string) (*QdrantIndex, error) {
	if _, err := localOnlyURL(base); err != nil {
		return nil, err
	}
	if collection == "" {
		return nil, fmt.Errorf("memory: qdrant collection name is required")
	}
	return &QdrantIndex{Base: strings.TrimRight(base, "/"), Collection: collection, Client: localClient()}, nil
}

func (q *QdrantIndex) do(ctx context.Context, method, path string, body interface{}) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, q.Base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("memory: qdrant %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return raw, nil
}

// qdrantPointID maps a vault record id to the UUID shape Qdrant
// requires for point ids (deterministic, so upsert/delete/rebuild
// address the same point); the record id itself rides in payload.
func qdrantPointID(recordID string) string {
	sum := sha256.Sum256([]byte("scarlix-memory:" + recordID))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-5" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

func (q *QdrantIndex) Upsert(ctx context.Context, r *Record, vector []float32) error {
	_, err := q.do(ctx, http.MethodPut,
		"/collections/"+url.PathEscape(q.Collection)+"/points?wait=true",
		map[string]interface{}{"points": []map[string]interface{}{{
			"id":     qdrantPointID(r.ID),
			"vector": vector,
			"payload": map[string]interface{}{
				"record_id": r.ID,
				"profile":   r.Profile, "kind": string(r.Kind),
				"status": string(r.Status), "shared_with": r.SharedWith,
			},
		}}})
	return err
}

func (q *QdrantIndex) Delete(ctx context.Context, id string) error {
	_, err := q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.Collection)+"/points/delete?wait=true",
		map[string]interface{}{"points": []string{qdrantPointID(id)}})
	return err
}

func (q *QdrantIndex) Search(ctx context.Context, vector []float32, limit int) ([]Hit, error) {
	raw, err := q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.Collection)+"/points/search",
		map[string]interface{}{"vector": vector, "limit": limit, "with_payload": true})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result []struct {
			ID      string  `json:"id"`
			Score   float64 `json:"score"`
			Payload struct {
				RecordID string `json:"record_id"`
				Profile  string `json:"profile"`
			} `json:"payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("memory: qdrant search response: %w", err)
	}
	hits := make([]Hit, 0, len(resp.Result))
	for _, r := range resp.Result {
		id := r.Payload.RecordID
		if id == "" {
			id = r.ID // pre-slice-B point; vault re-check still applies
		}
		hits = append(hits, Hit{ID: id, Profile: r.Payload.Profile, Score: r.Score})
	}
	return hits, nil
}

// EnsureCollection creates the collection (cosine, dim from the
// embedding model) when absent; an existing collection is left
// alone. Slice B: the operator no longer creates it by hand, but
// Qdrant itself is still external and opt-in.
func (q *QdrantIndex) EnsureCollection(ctx context.Context, dim int) error {
	if dim <= 0 {
		return fmt.Errorf("memory: qdrant collection dimension must be positive")
	}
	if _, err := q.do(ctx, http.MethodGet, "/collections/"+url.PathEscape(q.Collection), nil); err == nil {
		return nil // exists
	}
	_, err := q.do(ctx, http.MethodPut, "/collections/"+url.PathEscape(q.Collection),
		map[string]interface{}{"vectors": map[string]interface{}{"size": dim, "distance": "Cosine"}})
	return err
}

// ListIDs scrolls every point and returns the vault record ids
// from payload — the index side of the consistency check.
func (q *QdrantIndex) ListIDs(ctx context.Context) ([]string, error) {
	var ids []string
	var offset interface{}
	for page := 0; page < 1000; page++ {
		body := map[string]interface{}{"limit": 256, "with_payload": true, "with_vector": false}
		if offset != nil {
			body["offset"] = offset
		}
		raw, err := q.do(ctx, http.MethodPost,
			"/collections/"+url.PathEscape(q.Collection)+"/points/scroll", body)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Result struct {
				Points []struct {
					ID      string `json:"id"`
					Payload struct {
						RecordID string `json:"record_id"`
					} `json:"payload"`
				} `json:"points"`
				NextPageOffset interface{} `json:"next_page_offset"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("memory: qdrant scroll response: %w", err)
		}
		for _, p := range resp.Result.Points {
			id := p.Payload.RecordID
			if id == "" {
				id = p.ID
			}
			ids = append(ids, id)
		}
		if resp.Result.NextPageOffset == nil || len(resp.Result.Points) == 0 {
			return ids, nil
		}
		offset = resp.Result.NextPageOffset
	}
	return nil, fmt.Errorf("memory: qdrant scroll exceeded 1000 pages (refusing unbounded listing)")
}

// --- gateway embedder ------------------------------------------------------

// GatewayEmbedder embeds through the own ScarliHQ gateway
// (/v1/embeddings) with a per-profile key, so memory embedding is
// budgeted and audited like every other inference call. The key is
// supplied per profile by the wiring (never a master key).
type GatewayEmbedder struct {
	Base   string // http://127.0.0.1:8090
	Model  string
	Keys   map[string]string // profile -> gateway key
	Client *http.Client
}

func NewGatewayEmbedder(base, model string, keys map[string]string) (*GatewayEmbedder, error) {
	if _, err := localOnlyURL(base); err != nil {
		return nil, err
	}
	if model == "" {
		return nil, fmt.Errorf("memory: embedding model alias is required")
	}
	return &GatewayEmbedder{Base: strings.TrimRight(base, "/"), Model: model, Keys: keys, Client: localClient()}, nil
}

func (g *GatewayEmbedder) Embed(ctx context.Context, profile, text string) ([]float32, error) {
	key := g.Keys[profile]
	if key == "" {
		return nil, fmt.Errorf("memory: no gateway key configured for profile %q (embedding is per-profile, never a master key)", profile)
	}
	raw, _ := json.Marshal(map[string]interface{}{"model": g.Model, "input": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Base+"/v1/embeddings", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("memory: gateway embeddings HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("memory: gateway embeddings response carries no vector")
	}
	return out.Data[0].Embedding, nil
}

// --- qmd sidecar -----------------------------------------------------------

// QmdSearcher runs the external qmd tool over the vault directory.
// No shell, bounded time and output; qmd is an operator-installed
// sidecar, never vendored. Expected output: one JSON object per
// line, {"id": "mem-...", "score": 0.0} — the slice B contract.
type QmdSearcher struct {
	Bin      string
	VaultDir string
	Timeout  time.Duration
}

func (q *QmdSearcher) Search(ctx context.Context, profile, query string, limit int) ([]Hit, error) {
	if q.Bin == "" {
		return nil, fmt.Errorf("memory: qmd binary is not configured")
	}
	timeout := q.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, q.Bin, "search", "--vault", q.VaultDir,
		"--profile", profile, "--limit", fmt.Sprint(limit), "--", query)
	var buf bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &buf, n: 1 << 20}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("memory: qmd search: %w", err)
	}
	var hits []Hit
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var h struct {
			ID    string  `json:"id"`
			Score float64 `json:"score"`
		}
		if err := json.Unmarshal([]byte(line), &h); err != nil || h.ID == "" {
			continue
		}
		hits = append(hits, Hit{ID: h.ID, Profile: profile, Score: h.Score})
	}
	return hits, nil
}

type limitedWriter struct {
	w io.Writer
	n int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	l.n -= int64(len(p))
	return l.w.Write(p)
}
