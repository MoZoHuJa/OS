package inventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/storage"
)

func hostFixture(observed time.Time) *InventorySnapshotV2 {
	return &InventorySnapshotV2{
		SchemaVersion: SchemaVersionV2,
		SnapshotID:    "hostsnap0000000000000000000001",
		ObservedAt:    observed,
		Host: storage.HostResources{
			CPUThreads:        16,
			CPUModel:          "host cpu",
			RAMTotalBytes:     64 << 30,
			RAMAvailableBytes: 40 << 30,
		},
		GPUs: []GPU{{ID: "gpu.nvidia.0", UUID: "GPU-host-1", Index: 0, Vendor: "nvidia",
			Name: "RTX host", VRAMTotalMB: 16384, VRAMUsedMB: 1024, VRAMFreeMB: 15360, Healthy: true}},
		Storage:  []storage.Device{{ID: "storage.nvme.0", Kind: storage.DeviceNVMe, CapacityBytes: 2 << 40, AvailableBytes: 1 << 40, Healthy: true}},
		Runtimes: []Runtime{{ID: "sglang", Running: true, Healthy: true}},
		Models:   []ModelExecutionView{},
		Health:   []Health{},
		Sources:  []storage.SourceStatus{{Component: "gpus", Source: "nvidia-smi", Status: "ok"}},
	}
}

func TestHostSnapshotRoundTripKeepsUUID(t *testing.T) {
	now := time.Now().UTC()
	data, err := MarshalHostSnapshot(hostFixture(now), "scarlix-inventory")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"uuid":"GPU-host-1"`) {
		t.Fatalf("transport must carry the GPU uuid: %s", data)
	}
	snap, producer, err := ParseHostSnapshot(data, now)
	if err != nil {
		t.Fatal(err)
	}
	if producer != "scarlix-inventory" || snap.GPUs[0].UUID != "GPU-host-1" ||
		snap.Host.RAMAvailableBytes != 40<<30 || snap.Storage[0].AvailableBytes != 1<<40 {
		t.Fatalf("round-trip lost host facts: %+v", snap)
	}
}

func TestHostSnapshotValidationFailClosed(t *testing.T) {
	now := time.Now().UTC()
	good, _ := MarshalHostSnapshot(hostFixture(now), "p")
	cases := map[string]string{
		"wrong schema":     strings.Replace(string(good), HostInventorySchema, "scarlix.host-inventory/v99", 1),
		"gpu without uuid": strings.Replace(string(good), `"uuid":"GPU-host-1"`, `"uuid":""`, 1),
		"future dated":     "",
		"corrupt":          "{not json",
		"trailing":         string(good) + "{}",
	}
	future, _ := MarshalHostSnapshot(hostFixture(now.Add(time.Hour)), "p")
	cases["future dated"] = string(future)
	for name, data := range cases {
		if _, _, err := ParseHostSnapshot([]byte(data), now); err == nil {
			t.Errorf("%s: accepted, want fail-closed rejection", name)
		}
	}
	// Additive unknown fields are tolerated (schema evolution).
	additive := strings.Replace(string(good), `"producer":"p"`, `"producer":"p","future_field":1`, 1)
	if _, _, err := ParseHostSnapshot([]byte(additive), now); err != nil {
		t.Errorf("additive field rejected: %v", err)
	}
}

func TestBuildSnapshotV2HostFileFreshStaleMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host-inventory.json")
	t.Setenv(HostInventoryEnv, path)

	// Missing file: unavailable, zero capacity, stale under any policy
	// — never container numbers.
	snap, err := BuildSnapshotV2()
	if err != nil {
		t.Fatal(err)
	}
	if snap.FreshWithin(time.Hour) || snap.Host.RAMTotalBytes != 0 || len(snap.GPUs) != 0 {
		t.Fatalf("missing host file must fail closed, got %+v", snap.Host)
	}
	if len(snap.Sources) != 1 || snap.Sources[0].Status != "unavailable" {
		t.Fatalf("missing host file must name itself unavailable: %+v", snap.Sources)
	}

	// Fresh host file: host numbers win.
	if err := WriteHostSnapshot(path, hostFixture(time.Now().UTC()), "scarlix-inventory"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("published mode: %v %v", info, err)
	}
	snap, err = BuildSnapshotV2()
	if err != nil {
		t.Fatal(err)
	}
	if !snap.FreshWithin(60*time.Second) || snap.Host.CPUThreads != 16 || snap.GPUs[0].UUID != "GPU-host-1" {
		t.Fatalf("fresh host snapshot not consumed: %+v", snap)
	}

	// Stale host file: served AS stale (producer timestamp), not
	// refreshed by container collection.
	if err := WriteHostSnapshot(path, hostFixture(time.Now().UTC().Add(-10*time.Minute)), "scarlix-inventory"); err != nil {
		t.Fatal(err)
	}
	snap, err = BuildSnapshotV2()
	if err != nil {
		t.Fatal(err)
	}
	if snap.FreshWithin(60 * time.Second) {
		t.Fatalf("stale host snapshot must stay stale")
	}
	if snap.Host.CPUThreads != 16 {
		t.Fatalf("stale snapshot must still carry host provenance, got %+v", snap.Host)
	}
}
