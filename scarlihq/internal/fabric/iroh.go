package fabric

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeagent"
)

// v21.4 slice B: iroh transport, Go side.
//
// Architecture decision: iroh runs as a Rust SIDECAR process
// (scarlix-iroh-sidecar, source skeleton in scarlihq/iroh-sidecar/),
// never as FFI inside ScarliHQ. Reasons: iroh is Rust/QUIC with its
// own async runtime; a sidecar keeps the Go control plane free of
// cgo and of a second runtime, the sidecar can be restarted/upgraded
// independently, and its blast radius is one typed protocol. The
// price is one local hop, which is irrelevant at poll cadence.
//
// Topology: on the control plane the sidecar runs in "dial" mode and
// listens on a Unix socket; ScarliHQ speaks the framed protocol
// below to it. On each node the sidecar runs in "serve" mode,
// accepts iroh connections for ALPN IrohALPN from an allowlisted
// control-plane iroh identity, and forwards each request to the
// local node-agent HTTP API with the CP credential as Bearer — the
// agent's authorization model is unchanged. Transport is never
// authorization: the CP secret rides every request frame and the
// agent still verifies it; the iroh identity binding (enrolled node
// <-> iroh node id) is operator declaration today and must be
// recorded at enrollment before multi-host acceptance (slice D).
//
// Relay policy is fail-closed: default "disabled" (direct QUIC
// only). "self-hosted:<https-url>" uses the operator's relay.
// "public" (iroh's public relays/discovery) must be declared
// explicitly — a home fabric must never silently depend on, or leak
// node existence to, public infrastructure. The policy travels in
// every request frame; the sidecar refuses a frame whose policy
// does not match its own configuration.
//
// Wire protocol (local socket, one connection per call):
// 4-byte big-endian length + one JSON frame, both directions.
// Frames are capped at MaxSidecarFrame; ids must match; the
// protocol version must match exactly. Anything else is an error,
// never a partial result.

const (
	// IrohALPN is the iroh application protocol for fabric dial-out.
	IrohALPN = "scarlix/fabric/1"
	// SidecarProtocolVersion is the local Go<->sidecar frame version.
	SidecarProtocolVersion = 1
	// MaxSidecarFrame caps one frame in either direction. Inventory
	// snapshots are kilobytes; 1 MiB is generous headroom, not a
	// staging channel (artifact staging is slice C, over iroh-blobs,
	// never through this protocol).
	MaxSidecarFrame = 1 << 20
)

// RelayPolicy is the parsed relay/discovery stance.
type RelayPolicy struct {
	Mode string // "disabled" | "self-hosted" | "public"
	URL  string // self-hosted only
}

func (p RelayPolicy) String() string {
	if p.Mode == "self-hosted" {
		return "self-hosted:" + p.URL
	}
	return p.Mode
}

// ParseRelayPolicy parses SCARLIHQ_FABRIC_IROH_RELAY. Empty means
// disabled — the fail-closed default.
func ParseRelayPolicy(decl string) (RelayPolicy, error) {
	decl = strings.TrimSpace(decl)
	switch {
	case decl == "" || decl == "disabled":
		return RelayPolicy{Mode: "disabled"}, nil
	case decl == "public":
		return RelayPolicy{Mode: "public"}, nil
	case strings.HasPrefix(decl, "self-hosted:"):
		raw := strings.TrimSpace(strings.TrimPrefix(decl, "self-hosted:"))
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return RelayPolicy{}, fmt.Errorf("fabric: iroh relay %q refused (want self-hosted:https://host)", decl)
		}
		return RelayPolicy{Mode: "self-hosted", URL: strings.TrimRight(raw, "/")}, nil
	default:
		return RelayPolicy{}, fmt.Errorf("fabric: iroh relay policy %q refused (disabled|self-hosted:<https-url>|public)", decl)
	}
}

func validIrohNodeID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// HasIrohEndpoints reports whether any declared endpoint needs the
// iroh sidecar (main.go fails closed if the socket is undeclared).
func HasIrohEndpoints(eps []Endpoint) bool {
	for _, ep := range eps {
		if ep.Scheme == "iroh" {
			return true
		}
	}
	return false
}

type sidecarRequest struct {
	Version   int    `json:"v"`
	ID        string `json:"id"`
	Op        string `json:"op"` // "health" | "inventory"
	ALPN      string `json:"alpn"`
	NodeID    string `json:"node_id"`      // enrolled node id
	IrohNode  string `json:"iroh_node_id"` // iroh endpoint identity
	CPSecret  string `json:"cp_secret"`
	Relay     string `json:"relay"`
	TimeoutMS int64  `json:"timeout_ms"`
}

type sidecarResponse struct {
	Version   int                            `json:"v"`
	ID        string                         `json:"id"`
	OK        bool                           `json:"ok"`
	Error     *nodeagent.AgentError          `json:"error,omitempty"`
	Health    *nodeagent.HealthReport        `json:"health,omitempty"`
	Inventory *inventory.InventorySnapshotV2 `json:"inventory,omitempty"`
}

// IrohTransport implements Transport via the local sidecar socket.
type IrohTransport struct {
	nodeID     string
	irohNodeID string
	socketPath string
	cpSecret   string
	relay      RelayPolicy
	timeout    time.Duration
	dial       func(ctx context.Context, path string) (net.Conn, error)
}

func (t *IrohTransport) Health(ctx context.Context) (nodeagent.HealthReport, error) {
	resp, err := t.call(ctx, "health")
	if err != nil {
		return nodeagent.HealthReport{}, err
	}
	if resp.Health == nil {
		return nodeagent.HealthReport{}, fmt.Errorf("fabric: iroh sidecar health response for node %s carries no health report", t.nodeID)
	}
	return *resp.Health, nil
}

func (t *IrohTransport) Inventory(ctx context.Context) (*inventory.InventorySnapshotV2, error) {
	resp, err := t.call(ctx, "inventory")
	if err != nil {
		return nil, err
	}
	if resp.Inventory == nil {
		return nil, fmt.Errorf("fabric: iroh sidecar inventory response for node %s carries no snapshot", t.nodeID)
	}
	return resp.Inventory, nil
}

func (t *IrohTransport) call(ctx context.Context, op string) (*sidecarResponse, error) {
	if t.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.timeout)
		defer cancel()
	}
	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, fmt.Errorf("fabric: iroh request id: %w", err)
	}
	req := sidecarRequest{
		Version: SidecarProtocolVersion, ID: hex.EncodeToString(idBytes[:]),
		Op: op, ALPN: IrohALPN, NodeID: t.nodeID, IrohNode: t.irohNodeID,
		CPSecret: t.cpSecret, Relay: t.relay.String(),
		TimeoutMS: t.timeout.Milliseconds(),
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(payload) > MaxSidecarFrame {
		return nil, fmt.Errorf("fabric: iroh request frame too large (%d bytes)", len(payload))
	}
	conn, err := t.dial(ctx, t.socketPath)
	if err != nil {
		return nil, fmt.Errorf("fabric: iroh sidecar socket %s: %w", t.socketPath, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := conn.Write(append(hdr[:], payload...)); err != nil {
		return nil, fmt.Errorf("fabric: iroh sidecar write: %w", err)
	}
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("fabric: iroh sidecar read header: %w", err)
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxSidecarFrame {
		return nil, fmt.Errorf("fabric: iroh sidecar frame length %d refused (cap %d)", n, MaxSidecarFrame)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return nil, fmt.Errorf("fabric: iroh sidecar read frame: %w", err)
	}
	var resp sidecarResponse
	if err := json.Unmarshal(buf, &resp); err != nil {
		return nil, fmt.Errorf("fabric: iroh sidecar response is not valid JSON: %w", err)
	}
	if resp.Version != SidecarProtocolVersion {
		return nil, fmt.Errorf("fabric: iroh sidecar protocol version %d refused (want %d)", resp.Version, SidecarProtocolVersion)
	}
	if resp.ID != req.ID {
		return nil, fmt.Errorf("fabric: iroh sidecar response id mismatch (possible cross-talk, refused)")
	}
	if !resp.OK {
		if resp.Error != nil {
			return nil, resp.Error
		}
		return nil, fmt.Errorf("fabric: iroh sidecar reported failure without an error body")
	}
	return &resp, nil
}

// IrohTransportFactory builds iroh transports talking to the sidecar
// at socketPath (absolute Unix socket path). Fail-closed: missing
// socket path or CP secret is a construction error, and a non-iroh
// endpoint is refused rather than silently rerouted.
func IrohTransportFactory(socketPath, cpSecret string, relay RelayPolicy, timeout time.Duration) (TransportFactory, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, fmt.Errorf("fabric: iroh sidecar socket path %q must be absolute", socketPath)
	}
	if strings.TrimSpace(cpSecret) == "" {
		return nil, fmt.Errorf("fabric: iroh dial-out requires the CP credential (transport is not authorization)")
	}
	if relay.Mode == "" {
		relay = RelayPolicy{Mode: "disabled"}
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := net.Dialer{}
	return func(ep Endpoint) (Transport, error) {
		if ep.Scheme != "iroh" || !validIrohNodeID(ep.IrohNodeID) {
			return nil, fmt.Errorf("fabric: endpoint for node %s is not a valid iroh endpoint", ep.NodeID)
		}
		return &IrohTransport{
			nodeID: ep.NodeID, irohNodeID: ep.IrohNodeID,
			socketPath: socketPath, cpSecret: cpSecret,
			relay: relay, timeout: timeout,
			dial: func(ctx context.Context, path string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", path)
			},
		}, nil
	}, nil
}

// MixedTransportFactory dispatches by endpoint scheme: iroh
// endpoints to the iroh factory, http/https to the HTTP factory. An
// iroh endpoint with no iroh factory configured is an error at poll
// time (node marked unreachable), never a silent HTTP fallback.
func MixedTransportFactory(httpFactory, irohFactory TransportFactory) TransportFactory {
	return func(ep Endpoint) (Transport, error) {
		if ep.Scheme == "iroh" {
			if irohFactory == nil {
				return nil, fmt.Errorf("fabric: node %s declares iroh but no sidecar socket is configured (SCARLIHQ_FABRIC_IROH_SOCKET)", ep.NodeID)
			}
			return irohFactory(ep)
		}
		if httpFactory == nil {
			return nil, fmt.Errorf("fabric: node %s declares %s but no HTTP transport is configured", ep.NodeID, ep.Scheme)
		}
		return httpFactory(ep)
	}
}
