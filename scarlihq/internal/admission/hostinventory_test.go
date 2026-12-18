package admission

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
)

// v21.0 host inventory: admission in the container decides from the
// HOST snapshot file (SCARLIHQ_HOST_INVENTORY), not container-local
// collection. The fixture snapshot exists ONLY in the file — a local
// collect in this test process could never produce GPU-aaaa — so an
// allowed decision proves the host numbers drove it. A stale file is
// the same hard refusal as any stale snapshot.
func TestAdmitDecidesFromHostInventoryFile(t *testing.T) {
	f := newAdmissionFixture()
	path := filepath.Join(t.TempDir(), "host-inventory.json")
	t.Setenv(inventory.HostInventoryEnv, path)
	if err := inventory.WriteHostSnapshot(path, f.snap, "scarlix-inventory"); err != nil {
		t.Fatal(err)
	}
	l, err := NewLedger(filepath.Join(t.TempDir(), "admission-ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(DefaultPolicy(), ProductionSnapshotSource{}, f.models, l)
	d := m.Admit(baseRequest())
	if !d.Allowed {
		t.Fatalf("admission from host file refused: %s — %s", d.ReasonCode, d.Explanation)
	}
	if d.SnapshotID != f.snap.SnapshotID {
		t.Fatalf("decision must cite the host snapshot, got %q", d.SnapshotID)
	}

	// Stale host file: hard refusal, no container fallback.
	stale := *f.snap
	stale.ObservedAt = time.Now().UTC().Add(-10 * time.Minute)
	if err := inventory.WriteHostSnapshot(path, &stale, "scarlix-inventory"); err != nil {
		t.Fatal(err)
	}
	l2, err := NewLedger(filepath.Join(t.TempDir(), "admission-ledger2.json"))
	if err != nil {
		t.Fatal(err)
	}
	m2 := NewManager(DefaultPolicy(), ProductionSnapshotSource{}, f.models, l2)
	d2 := m2.Admit(baseRequest())
	if d2.Allowed || d2.ReasonCode != ReasonSnapshotStale {
		t.Fatalf("stale host file decision=%+v, want snapshot-stale refusal", d2)
	}
}
