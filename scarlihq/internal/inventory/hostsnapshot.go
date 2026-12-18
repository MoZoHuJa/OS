// Package inventory — the host-bridge snapshot transport (v21.0).
//
// THE PROBLEM (audit, v21.0 host inventory): ScarliHQ runs in a
// container with NO docker.sock and NO nvidia runtime (the v18.0
// host-bridge architecture). BuildSnapshotV2 inside that container
// therefore measures the CONTAINER's view: /proc/self/mounts is the
// container mount table (storage devices invisible), nvidia-smi and
// docker are absent (GPUs/runtimes "unavailable"), and /proc figures
// describe whatever the container runtime chose to expose. Admission
// then decides from wrong numbers or fail-closed refuses everything.
//
// THE FIX rides the EXISTING privilege boundary, unchanged: a
// host-side producer (scarlix-inventory --host-snapshot, invoked by
// the scarlix-host-bridge timer every 5s next to host-status.json)
// builds the snapshot ON THE HOST and publishes it atomically to
// /var/lib/scarlix/host-inventory.json — already bind-mounted
// read-only into the container. ScarliHQ only READS that file. No
// docker.sock, no privileged container, no new write surface.
//
// CONTRACT:
//   - The transport schema is versioned ("scarlix.host-inventory/v1")
//     and additive: unknown fields are tolerated, required fields are
//     validated. The inner snapshot keeps the v2 schema verbatim.
//   - GPU UUIDs travel in the transport (admission identity) even
//     though the public v2 JSON deliberately excludes them
//     (GPU.UUID is json:"-"). The file lives on the same ro mount as
//     host-status.json; it is never served as-is by the API.
//   - Freshness is the PRODUCER's ObservedAt, evaluated at
//     consumption time by the existing policy (admission hard-refuses
//     stale, resources labels stale + allocatable NULL). A stale file
//     is served AS stale — never silently replaced by container
//     numbers.
//   - Activation is explicit: SCARLIHQ_HOST_INVENTORY=<path> (set in
//     the ScarliHQ compose). When set, the file is REQUIRED: missing,
//     corrupt, wrong-schema, or future-dated input yields an
//     "unavailable" snapshot (zero capacity, stale by construction)
//     with the failure named in Sources — fail-closed, never a
//     fallback to measuring the container. When unset (host-side
//     binaries: scarlix-inventory itself, the node agent, dev), the
//     local collectors run as before.
package inventory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/storage"
)

// HostInventorySchema identifies the transport file schema.
const HostInventorySchema = "scarlix.host-inventory/v1"

// HostInventoryEnv names the env var that switches BuildSnapshotV2 to
// the host-bridge file (the container deployment sets it; host-side
// producers must NOT, or they would read their own output).
const HostInventoryEnv = "SCARLIHQ_HOST_INVENTORY"

// DefaultHostInventoryPath is where the host-bridge timer publishes
// the snapshot (same directory as host-status.json, ro-mounted into
// the ScarliHQ container).
const DefaultHostInventoryPath = "/var/lib/scarlix/host-inventory.json"

// hostSnapshotMaxBytes caps the transport file (a snapshot with
// hundreds of models is still far below this; the cap keeps a corrupt
// or hostile file from exhausting memory in the LAN-facing process).
const hostSnapshotMaxBytes = 8 << 20

// hostSnapshotFutureSkew bounds producer clock skew (the same 30s the
// host-status reader allows). A snapshot dated further into the
// future would defeat every freshness policy — rejected, not clamped.
const hostSnapshotFutureSkew = 30 * time.Second

// hostGPU is the transport GPU record: the frozen v1 GPU fields PLUS
// the hardware UUID admission keys on. The embedded GPU's own UUID
// field is json:"-", so the outer field is the only uuid on the wire.
type hostGPU struct {
	GPU
	UUID string `json:"uuid"`
}

// hostSnapshotPayload mirrors InventorySnapshotV2 with transport GPUs.
type hostSnapshotPayload struct {
	SchemaVersion string                 `json:"schema_version"`
	SnapshotID    string                 `json:"snapshot_id"`
	ObservedAt    time.Time              `json:"observed_at"`
	Host          storage.HostResources  `json:"host"`
	GPUs          []hostGPU              `json:"gpus"`
	Storage       []storage.Device       `json:"storage"`
	Runtimes      []Runtime              `json:"runtimes"`
	Models        []ModelExecutionView   `json:"models"`
	Health        []Health               `json:"health"`
	Sources       []storage.SourceStatus `json:"sources"`
}

// hostSnapshotFile is the on-disk transport envelope.
type hostSnapshotFile struct {
	SchemaVersion string              `json:"schema_version"`
	Producer      string              `json:"producer"`
	Snapshot      hostSnapshotPayload `json:"snapshot"`
}

// MarshalHostSnapshot renders a snapshot as transport JSON. Producer
// is a free-form identity string ("scarlix-inventory") carried for
// provenance; consumers validate the schema, not the producer name.
func MarshalHostSnapshot(snap *InventorySnapshotV2, producer string) ([]byte, error) {
	if snap == nil {
		return nil, fmt.Errorf("host snapshot: nil snapshot")
	}
	payload := hostSnapshotPayload{
		SchemaVersion: snap.SchemaVersion,
		SnapshotID:    snap.SnapshotID,
		ObservedAt:    snap.ObservedAt,
		Host:          snap.Host,
		GPUs:          make([]hostGPU, 0, len(snap.GPUs)),
		Storage:       snap.Storage,
		Runtimes:      snap.Runtimes,
		Models:        snap.Models,
		Health:        snap.Health,
		Sources:       snap.Sources,
	}
	for _, g := range snap.GPUs {
		payload.GPUs = append(payload.GPUs, hostGPU{GPU: g, UUID: g.UUID})
	}
	return json.Marshal(hostSnapshotFile{
		SchemaVersion: HostInventorySchema,
		Producer:      producer,
		Snapshot:      payload,
	})
}

// WriteHostSnapshot publishes the transport file atomically (tmp in
// the same directory + rename, mode 0644 — the container reader is a
// different uid; the content carries no secrets, same posture as
// host-status.json). A crash mid-write leaves the previous snapshot
// in place to age into staleness, never a torn file.
func WriteHostSnapshot(path string, snap *InventorySnapshotV2, producer string) error {
	data, err := MarshalHostSnapshot(snap, producer)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".host-inventory-*.tmp")
	if err != nil {
		return fmt.Errorf("host snapshot: create temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("host snapshot: write: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return fmt.Errorf("host snapshot: chmod: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("host snapshot: close: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("host snapshot: publish: %w", err)
	}
	return nil
}

// ParseHostSnapshot validates transport JSON and returns the snapshot.
// Validation is fail-closed on identity/freshness fields (schema,
// snapshot id, observed_at, GPU UUIDs, impossible capacities) and
// tolerant of additive unknown fields (schema evolution).
func ParseHostSnapshot(data []byte, now time.Time) (*InventorySnapshotV2, string, error) {
	if len(data) == 0 || len(data) > hostSnapshotMaxBytes {
		return nil, "", fmt.Errorf("host snapshot: size %d outside (0, %d]", len(data), hostSnapshotMaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var file hostSnapshotFile
	if err := dec.Decode(&file); err != nil {
		return nil, "", fmt.Errorf("host snapshot: decode: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, "", fmt.Errorf("host snapshot: trailing data after JSON document")
	}
	if file.SchemaVersion != HostInventorySchema {
		return nil, "", fmt.Errorf("host snapshot: schema %q, want %q", file.SchemaVersion, HostInventorySchema)
	}
	p := file.Snapshot
	if p.SchemaVersion != SchemaVersionV2 {
		return nil, "", fmt.Errorf("host snapshot: inner schema %q, want %q", p.SchemaVersion, SchemaVersionV2)
	}
	if strings.TrimSpace(p.SnapshotID) == "" || len(p.SnapshotID) > 128 {
		return nil, "", fmt.Errorf("host snapshot: snapshot_id missing or oversized")
	}
	if p.ObservedAt.IsZero() {
		return nil, "", fmt.Errorf("host snapshot: observed_at missing — freshness cannot be evaluated")
	}
	if p.ObservedAt.After(now.Add(hostSnapshotFutureSkew)) {
		return nil, "", fmt.Errorf("host snapshot: observed_at %s is in the future (clock skew beyond %s) — freshness would be forged",
			p.ObservedAt.Format(time.RFC3339), hostSnapshotFutureSkew)
	}
	if p.Host.CPUThreads < 0 {
		return nil, "", fmt.Errorf("host snapshot: negative cpu_threads")
	}
	if p.Host.RAMTotalBytes > 0 && p.Host.RAMAvailableBytes > p.Host.RAMTotalBytes {
		return nil, "", fmt.Errorf("host snapshot: ram_available exceeds ram_total — impossible capacity")
	}
	snap := &InventorySnapshotV2{
		SchemaVersion: p.SchemaVersion,
		SnapshotID:    p.SnapshotID,
		ObservedAt:    p.ObservedAt,
		Host:          p.Host,
		GPUs:          make([]GPU, 0, len(p.GPUs)),
		Storage:       p.Storage,
		Runtimes:      p.Runtimes,
		Models:        p.Models,
		Health:        p.Health,
		Sources:       p.Sources,
	}
	for i, hg := range p.GPUs {
		g := hg.GPU
		g.UUID = strings.TrimSpace(hg.UUID)
		if g.UUID == "" {
			return nil, "", fmt.Errorf("host snapshot: gpus[%d] has no uuid — admission identity cannot be established", i)
		}
		if g.VRAMTotalMB < 0 || g.VRAMUsedMB < 0 || g.VRAMFreeMB < 0 ||
			g.VRAMFreeMB > g.VRAMTotalMB || g.VRAMUsedMB > g.VRAMTotalMB {
			return nil, "", fmt.Errorf("host snapshot: gpus[%d] VRAM figures impossible (total=%d used=%d free=%d)",
				i, g.VRAMTotalMB, g.VRAMUsedMB, g.VRAMFreeMB)
		}
		snap.GPUs = append(snap.GPUs, g)
	}
	for i, d := range snap.Storage {
		if d.CapacityBytes > 0 && d.AvailableBytes > d.CapacityBytes {
			return nil, "", fmt.Errorf("host snapshot: storage[%d] available exceeds capacity — impossible capacity", i)
		}
	}
	// The []-not-null contract survives the transport.
	if snap.Storage == nil {
		snap.Storage = []storage.Device{}
	}
	if snap.Runtimes == nil {
		snap.Runtimes = []Runtime{}
	}
	if snap.Models == nil {
		snap.Models = []ModelExecutionView{}
	}
	if snap.Health == nil {
		snap.Health = []Health{}
	}
	if snap.Sources == nil {
		snap.Sources = []storage.SourceStatus{}
	}
	return snap, file.Producer, nil
}

// LoadHostSnapshot reads and validates the transport file at path.
func LoadHostSnapshot(path string) (*InventorySnapshotV2, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("host snapshot: open %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, hostSnapshotMaxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("host snapshot: read %s: %w", path, err)
	}
	return ParseHostSnapshot(data, time.Now().UTC())
}

// unavailableHostSnapshot is the fail-closed answer when the host
// file is configured but unusable: zero capacity, ObservedAt zero
// (stale under every policy), the failure named in Sources. It is
// NEVER the container's own numbers dressed as host truth.
func unavailableHostSnapshot(path string, err error) *InventorySnapshotV2 {
	return &InventorySnapshotV2{
		SchemaVersion: SchemaVersionV2,
		SnapshotID:    "host-inventory-unavailable",
		GPUs:          []GPU{},
		Storage:       []storage.Device{},
		Runtimes:      []Runtime{},
		Models:        []ModelExecutionView{},
		Health:        []Health{},
		Sources: []storage.SourceStatus{{
			Component: "host-inventory",
			Source:    path,
			Status:    "unavailable",
			Detail: fmt.Sprintf("host inventory unavailable: %v — capacity is UNKNOWN (fail-closed); container-local numbers are never substituted",
				err),
		}},
	}
}

// buildSnapshotV2FromHostFile is BuildSnapshotV2's container path.
func buildSnapshotV2FromHostFile(path string) (*InventorySnapshotV2, error) {
	snap, producer, err := LoadHostSnapshot(path)
	if err != nil {
		return unavailableHostSnapshot(path, err), nil
	}
	if producer == "" {
		producer = "unknown producer"
	}
	snap.Sources = append(snap.Sources, storage.SourceStatus{
		Component: "host-inventory",
		Source:    path,
		Status:    "ok",
		Detail: fmt.Sprintf("host snapshot by %s, observed %s — freshness evaluated against the producer timestamp",
			producer, snap.ObservedAt.Format(time.RFC3339)),
	})
	return snap, nil
}
