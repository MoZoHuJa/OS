// Package media is the v21.6 slice A policy seam for creative
// workloads (roadmap §3.6, decision 14B).
//
// ComfyUI itself is a GPL-3.0 service. It is never linked into
// ScarliHQ: the MIT core only evaluates this typed admission policy
// and, in later slices, talks to the isolated service over its API.
// A ComfyUI job may use the GPU only in creative mode, with a
// verified and licensed model manifest, allowlisted custom nodes,
// and a VRAM request that fits the capacity reported by admission.
// Every uncertainty fails closed.
package media

import (
	"regexp"
	"sort"
	"strings"

	"github.com/MoZoHuJa/OS/scarlihq/internal/scarlix_mode"
)

var customNodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ComfyUIRequest is the complete typed input to the admission
// policy. It deliberately has no image, command, path, port or
// workflow payload: those belong to the signed deploy definition
// and the isolated service, never to the caller of this gate.
type ComfyUIRequest struct {
	ProfileID             string
	Mode                  string
	RequestedVRAMBytes    uint64
	AvailableVRAMBytes    uint64
	ModelManifestVerified bool
	ModelLicence          string
	CustomNodes           []string
	AllowlistedNodes      map[string]bool
}

// Decision is the admission result. Reasons are stable,
// machine-readable refusal codes; empty means admitted.
type Decision struct {
	Admitted bool
	Reasons  []string
}

// EvaluateComfyUI applies the creative-workload admission policy.
// It does not reserve capacity itself: the caller must pass the
// available VRAM from the admission ledger and record the
// reservation/release in the joined lifecycle before starting the
// isolated service. Keeping the policy pure makes every refusal
// testable without a GPU or a running ComfyUI.
func EvaluateComfyUI(req ComfyUIRequest) Decision {
	var reasons []string
	if strings.TrimSpace(req.ProfileID) == "" {
		reasons = append(reasons, "profile_required")
	}
	def, ok := scarlix_mode.Lookup(req.Mode)
	if !ok || def.GPUOwner != "creative" {
		reasons = append(reasons, "creative_mode_required")
	}
	if req.RequestedVRAMBytes == 0 {
		reasons = append(reasons, "vram_request_required")
	} else if req.AvailableVRAMBytes == 0 || req.RequestedVRAMBytes > req.AvailableVRAMBytes {
		reasons = append(reasons, "vram_unavailable")
	}
	if !req.ModelManifestVerified {
		reasons = append(reasons, "model_manifest_unverified")
	}
	if strings.TrimSpace(req.ModelLicence) == "" {
		reasons = append(reasons, "model_licence_required")
	}
	seen := map[string]bool{}
	for _, node := range req.CustomNodes {
		if !customNodeRe.MatchString(node) || seen[node] || !req.AllowlistedNodes[node] {
			reasons = append(reasons, "custom_node_not_allowlisted")
			break
		}
		seen[node] = true
	}
	sort.Strings(reasons)
	return Decision{Admitted: len(reasons) == 0, Reasons: reasons}
}
