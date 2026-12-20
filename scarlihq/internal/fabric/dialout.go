package fabric

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeagent"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeidentity"
)

// v21.4 slice A: control-plane dial-out core.
//
// Until now the fabric was push-only in production: agents pushed
// inventory/executions to the control plane, and the typed nodeagent
// Client existed but was never instantiated by main.go (roadmap v21.4:
// "CP→agent dial-out zapojiť v produkčnom main.go (dnes not wired)").
//
// This file is the transport-agnostic core of that dial-out. The
// Transport interface is the seam a future iroh transport implements
// (iroh is Rust; slice A deliberately adds no new runtime dependency).
// Today the only implementation is the existing HTTP nodeagent client,
// which works over LAN/Tailscale. Transport is never authorization:
// every call still carries the control-plane credential, and an
// observation is recorded only for an enrolled ACTIVE node
// (Registry.ObserveInventory refuses quarantined/unknown nodes).
//
// Failure semantics follow design §4.1: a failed poll marks the node
// unreachable — capacity becomes UNKNOWN, the last snapshot is
// retained, reservations stay held. Nothing here allocates, starts or
// stops work; dial-out observation is read-only in slice A.

// Transport is the typed control-plane → node-agent boundary the
// dial-out poller needs. Implementations: HTTP (nodeagent.Client)
// today, iroh (slice B) later. Both must carry the control-plane
// credential on every call; the transport itself grants nothing.
type Transport interface {
	Health(ctx context.Context) (nodeagent.HealthReport, error)
	Inventory(ctx context.Context) (*inventory.InventorySnapshotV2, error)
}

// Endpoint declares one dial-out target: an enrolled node ID and where
// its agent listens. LatencyClass is operator-declared control-plane
// knowledge, never an agent self-declaration ("" defaults to C).
type Endpoint struct {
	NodeID       string
	BaseURL      string
	LatencyClass string
	// Scheme is "http", "https" or "iroh" (slice B). For iroh
	// endpoints BaseURL is the declaration "iroh://<node-id>" and
	// IrohNodeID is the 64-hex iroh endpoint identity.
	Scheme     string
	IrohNodeID string
}

// ParseEndpoints parses the operator declaration
// "node-a=http://192.168.1.10:8420;node-b=https://node-b:8420".
// Unlike the latency declaration (skip-and-default), a malformed
// dial-out declaration is a hard error: silently dropping a node the
// operator believes is polled would hide exactly the failure dial-out
// exists to surface. Fail-closed on: empty declaration, duplicate or
// invalid node IDs, non-http(s) schemes, URLs with userinfo/query/
// fragment (credentials never ride in the URL).
func ParseEndpoints(decl string) ([]Endpoint, error) {
	decl = strings.TrimSpace(decl)
	if decl == "" {
		return nil, fmt.Errorf("fabric: dial-out endpoint declaration is empty")
	}
	seen := make(map[string]bool)
	var out []Endpoint
	for _, entry := range strings.Split(decl, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("fabric: malformed dial-out entry %q (want node=url)", entry)
		}
		nodeID := strings.TrimSpace(parts[0])
		rawURL := strings.TrimSpace(parts[1])
		if err := nodeidentity.ValidateNodeID(nodeID); err != nil {
			return nil, fmt.Errorf("fabric: dial-out entry %q: %w", entry, err)
		}
		if seen[nodeID] {
			return nil, fmt.Errorf("fabric: duplicate dial-out endpoint for node %s", nodeID)
		}
		seen[nodeID] = true
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("fabric: dial-out endpoint for node %s: %w", nodeID, err)
		}
		if u.Scheme == "iroh" {
			// Slice B: iroh://<64-hex endpoint identity>, nothing
			// else. The identity is a public key, not a credential;
			// the CP secret still rides every call.
			if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" || (u.Path != "" && u.Path != "/") {
				return nil, fmt.Errorf("fabric: iroh endpoint for node %s: want exactly iroh://<64-hex-node-id>", nodeID)
			}
			if !validIrohNodeID(u.Host) {
				return nil, fmt.Errorf("fabric: iroh endpoint for node %s: node id %q is not 64 lowercase hex characters", nodeID, u.Host)
			}
			out = append(out, Endpoint{NodeID: nodeID, BaseURL: "iroh://" + u.Host, Scheme: "iroh", IrohNodeID: u.Host})
			continue
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("fabric: dial-out endpoint for node %s: scheme %q refused (http/https/iroh only)", nodeID, u.Scheme)
		}
		if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("fabric: dial-out endpoint for node %s: URL must be scheme://host[:port][/path] without userinfo, query or fragment", nodeID)
		}
		out = append(out, Endpoint{NodeID: nodeID, BaseURL: strings.TrimRight(rawURL, "/"), Scheme: u.Scheme})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("fabric: dial-out endpoint declaration has no entries")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out, nil
}

// TransportFactory builds the transport for one endpoint. The default
// factory is the HTTP nodeagent client carrying the control-plane
// credential; tests and the future iroh transport inject their own.
type TransportFactory func(ep Endpoint) (Transport, error)

// HTTPTransportFactory returns the slice-A factory: the typed HTTP
// client with the control-plane credential. The credential is
// required — dial-out without it would be unauthenticated polling.
func HTTPTransportFactory(cpSecret string, timeout time.Duration) TransportFactory {
	return func(ep Endpoint) (Transport, error) {
		return nodeagent.NewClient(ep.BaseURL, cpSecret, timeout)
	}
}

// PollResult is one node's dial-out outcome. Err is nil only when a
// fresh observation was recorded. Audit consumers get node + outcome,
// never credentials or snapshot contents.
type PollResult struct {
	NodeID   string
	Observed bool
	Err      error
}

// Poller polls declared endpoints into the observational Registry.
// Safe for concurrent use; PollOnce polls sequentially (node counts
// are household-scale and each call has its own timeout).
type Poller struct {
	registry  *Registry
	endpoints []Endpoint
	factory   TransportFactory
	interval  time.Duration
}

// DefaultDialoutInterval keeps observations inside the 30s remote
// freshness window with margin for one missed poll.
const DefaultDialoutInterval = 10 * time.Second

// NewPoller validates the wiring fail-closed: registry, at least one
// endpoint and a factory are all required.
func NewPoller(registry *Registry, endpoints []Endpoint, factory TransportFactory, interval time.Duration) (*Poller, error) {
	if registry == nil {
		return nil, fmt.Errorf("fabric: dial-out poller requires a registry")
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("fabric: dial-out poller requires at least one endpoint")
	}
	if factory == nil {
		return nil, fmt.Errorf("fabric: dial-out poller requires a transport factory")
	}
	if interval <= 0 {
		interval = DefaultDialoutInterval
	}
	eps := append([]Endpoint(nil), endpoints...)
	sort.Slice(eps, func(i, j int) bool { return eps[i].NodeID < eps[j].NodeID })
	return &Poller{registry: registry, endpoints: eps, factory: factory, interval: interval}, nil
}

// Interval returns the configured poll interval.
func (p *Poller) Interval() time.Duration { return p.interval }

// Endpoints returns a copy of the declared endpoints.
func (p *Poller) Endpoints() []Endpoint { return append([]Endpoint(nil), p.endpoints...) }

// PollOnce polls every endpoint once. A node whose health or
// inventory call fails — or whose observation is refused because the
// node is not enrolled ACTIVE (quarantine/revocation) — is marked
// unreachable; its last snapshot is retained and capacity reads as
// UNKNOWN, never as zero. One node's failure never blocks the rest.
func (p *Poller) PollOnce(ctx context.Context) []PollResult {
	results := make([]PollResult, 0, len(p.endpoints))
	for _, ep := range p.endpoints {
		results = append(results, p.pollNode(ctx, ep))
	}
	return results
}

func (p *Poller) pollNode(ctx context.Context, ep Endpoint) PollResult {
	fail := func(err error) PollResult {
		p.registry.MarkUnreachable(ep.NodeID)
		return PollResult{NodeID: ep.NodeID, Err: err}
	}
	transport, err := p.factory(ep)
	if err != nil {
		return fail(fmt.Errorf("fabric: dial-out transport for node %s: %w", ep.NodeID, err))
	}
	if _, err := transport.Health(ctx); err != nil {
		return fail(fmt.Errorf("fabric: dial-out health for node %s: %w", ep.NodeID, err))
	}
	snap, err := transport.Inventory(ctx)
	if err != nil {
		return fail(fmt.Errorf("fabric: dial-out inventory for node %s: %w", ep.NodeID, err))
	}
	if err := p.registry.ObserveInventory(ep.NodeID, snap, ep.LatencyClass); err != nil {
		return fail(err)
	}
	return PollResult{NodeID: ep.NodeID, Observed: true}
}

// Run polls immediately, then on the interval, until ctx is done.
// onResult (optional) receives each round's results for logging/audit.
func (p *Poller) Run(ctx context.Context, onResult func([]PollResult)) {
	poll := func() {
		results := p.PollOnce(ctx)
		if onResult != nil {
			onResult(results)
		}
	}
	poll()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}
