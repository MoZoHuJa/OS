package scarlix_mode

import "testing"

// v21.5 slice D: canonical definitions + GPU arbitration.
func TestDefinitionsCoverRoadmapModes(t *testing.T) {
	for _, id := range []string{"ai", "game", "creative", "tv", "offline"} {
		if _, ok := Lookup(id); !ok {
			t.Errorf("roadmap mode %q missing from definitions", id)
		}
	}
	seen := map[string]bool{}
	for _, d := range Definitions() {
		if seen[d.ID] {
			t.Errorf("duplicate mode %q", d.ID)
		}
		seen[d.ID] = true
		if d.GPUOwner == "" || d.Description == "" {
			t.Errorf("mode %q lacks owner/description", d.ID)
		}
	}
}

func TestInferenceAdmittedOnlyWhenInferenceOwnsGPU(t *testing.T) {
	for mode, want := range map[string]bool{
		"ai": true, "turbo": true,
		"game": false, "creative": false, "tv": false,
		"offline": false, "stop": false, "unknown": false, "": false,
	} {
		if got := InferenceAdmitted(mode); got != want {
			t.Errorf("InferenceAdmitted(%q)=%v want %v", mode, got, want)
		}
	}
}

func TestForeignProcessStopNeedsConfirmationFlag(t *testing.T) {
	for _, id := range []string{"ai", "turbo"} {
		d, _ := Lookup(id)
		if !d.StopsForeignProcesses {
			t.Errorf("mode %q must declare StopsForeignProcesses", id)
		}
	}
	for _, id := range []string{"game", "creative", "tv", "offline", "stop"} {
		d, _ := Lookup(id)
		if d.StopsForeignProcesses {
			t.Errorf("mode %q must not stop foreign processes", id)
		}
	}
}

func TestAvailableModesMatchesDefinitions(t *testing.T) {
	m := NewForTest(t.TempDir() + "/desired-mode")
	ids := m.AvailableModes()
	if len(ids) != len(Definitions()) {
		t.Fatalf("AvailableModes %v vs definitions %d", ids, len(Definitions()))
	}
	for _, id := range ids {
		if _, ok := Lookup(id); !ok {
			t.Errorf("AvailableModes contains undefined %q", id)
		}
	}
}
