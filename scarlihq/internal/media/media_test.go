package media

import "testing"

func validRequest() ComfyUIRequest {
	return ComfyUIRequest{
		ProfileID:             "operator",
		Mode:                  "creative",
		RequestedVRAMBytes:    8 << 30,
		AvailableVRAMBytes:    16 << 30,
		ModelManifestVerified: true,
		ModelLicence:          "Apache-2.0",
		CustomNodes:           []string{"example-node"},
		AllowlistedNodes:      map[string]bool{"example-node": true},
	}
}

func TestEvaluateComfyUIAdmitsCreativeWorkload(t *testing.T) {
	if d := EvaluateComfyUI(validRequest()); !d.Admitted || len(d.Reasons) != 0 {
		t.Fatalf("decision=%+v, want admitted", d)
	}
}

func TestEvaluateComfyUIRefusesFailClosed(t *testing.T) {
	cases := map[string]func(*ComfyUIRequest){
		"profile":   func(r *ComfyUIRequest) { r.ProfileID = "" },
		"mode":      func(r *ComfyUIRequest) { r.Mode = "ai" },
		"unknown":   func(r *ComfyUIRequest) { r.Mode = "surprise" },
		"vram-zero": func(r *ComfyUIRequest) { r.RequestedVRAMBytes = 0 },
		"vram-over": func(r *ComfyUIRequest) { r.RequestedVRAMBytes = r.AvailableVRAMBytes + 1 },
		"manifest":  func(r *ComfyUIRequest) { r.ModelManifestVerified = false },
		"licence":   func(r *ComfyUIRequest) { r.ModelLicence = "" },
		"node":      func(r *ComfyUIRequest) { r.CustomNodes = []string{"not-allowlisted"} },
		"node-dupe": func(r *ComfyUIRequest) { r.CustomNodes = []string{"example-node", "example-node"} },
		"node-path": func(r *ComfyUIRequest) { r.CustomNodes = []string{"../escape"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := validRequest()
			mutate(&req)
			if d := EvaluateComfyUI(req); d.Admitted || len(d.Reasons) == 0 {
				t.Fatalf("decision=%+v, want refusal with reasons", d)
			}
		})
	}
}
