package actionrun

import "testing"

func TestGPUModelMatchesWholeTokens(t *testing.T) {
	cases := []struct {
		model, wanted string
		want          bool
	}{
		{"NVIDIA A100 80GB", "a100", true},
		{"A100", "a100", true},
		{"NVIDIA A100-SXM4-80GB", "A100", true},
		{"NVIDIA GeForce RTX 4090", "rtx 4090", true},
		{"NVIDIA RTX A1000", "A100", false},
		{"NVIDIA L40S", "L4", false},
		{"NVIDIA A100", "", false},
		{"NVIDIA A100", " - ", false},
	}
	for _, c := range cases {
		if got := GPUModelMatches(c.model, c.wanted); got != c.want {
			t.Errorf("GPUModelMatches(%q, %q) = %v, want %v", c.model, c.wanted, got, c.want)
		}
	}
}
