package scarlix_mode

// Canonical mode definitions (v21.5 slice D). This table is the single
// source of truth for mode IDs, GPU ownership and admission policy;
// docs/MODES.md mirrors it and smoke check_69 fails if they drift.
// scarlix-mode (host shell) implements the transitions; ScarliHQ only
// requests them and arbitrates GPU admission against the current mode.
//
// GPU arbitration rule: exactly one GPU owner at a time. Inference is
// admitted only when the mode owner is inference (ai/turbo) or CPU
// offline; game/creative/tv own the GPU for their workload and new
// inference reservations are refused instead of competing for VRAM.
type Definition struct {
	ID          string
	GPUOwner    string // inference | game | creative | streaming | cpu | none
	Description string
	// StopsForeignProcesses marks transitions that would terminate
	// user processes ScarLiXoS did not start (steam/lutris on ai).
	// Such a switch needs explicit operator confirmation on the host
	// (scarlix-mode --confirm-kill-games); never a silent killall.
	StopsForeignProcesses bool
}

var definitions = []Definition{
	{ID: "ai", GPUOwner: "inference", Description: "AI inference owns the GPU", StopsForeignProcesses: true},
	{ID: "game", GPUOwner: "game", Description: "Gamescope/Steam session owns the GPU"},
	{ID: "creative", GPUOwner: "creative", Description: "ComfyUI creative workload owns the GPU"},
	{ID: "tv", GPUOwner: "streaming", Description: "Sunshine TV streaming owns the GPU"},
	{ID: "offline", GPUOwner: "cpu", Description: "CPU-only BeeLlama, no GPU inference"},
	{ID: "turbo", GPUOwner: "inference", Description: "All inference engines, max GPU", StopsForeignProcesses: true},
	{ID: "stop", GPUOwner: "none", Description: "AI stack stopped, dashboard/infra stay"},
}

// Definitions returns the canonical mode table in display order.
func Definitions() []Definition {
	out := make([]Definition, len(definitions))
	copy(out, definitions)
	return out
}

// Lookup returns the definition for a mode ID.
func Lookup(id string) (Definition, bool) {
	for _, d := range definitions {
		if d.ID == id {
			return d, true
		}
	}
	return Definition{}, false
}

// InferenceAdmitted reports whether new GPU inference work may be
// admitted while the host is in the given mode. Unknown modes fail
// closed: no admission on a guess.
func InferenceAdmitted(mode string) bool {
	d, ok := Lookup(mode)
	return ok && d.GPUOwner == "inference"
}
