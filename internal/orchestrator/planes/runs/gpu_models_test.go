package runs

import (
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestGPUMismatchMatchesModelsOnWholeTokens(t *testing.T) {
	worker := domain.Resources{GPUModel: "NVIDIA A100-SXM4-80GB", GPUVRAMBytes: 80 << 30}
	if gpuMismatch(&actionrun.GPURequest{Count: 1, Models: []string{"a100"}}, worker) {
		t.Fatal("a100 should match NVIDIA A100-SXM4-80GB")
	}
	if !gpuMismatch(&actionrun.GPURequest{Count: 1, Models: []string{"A1000"}}, worker) {
		t.Fatal("A1000 should not match an A100")
	}
	if !gpuMismatch(&actionrun.GPURequest{Count: 1, Models: []string{"A100"}, MinVRAMBytes: 96 << 30}, worker) {
		t.Fatal("a card below min_vram_bytes should not match")
	}
	if gpuMismatch(nil, worker) {
		t.Fatal("no GPU request never mismatches")
	}
}

func TestBesideHeadGPUKeepsTheMoreSpecificCommonModel(t *testing.T) {
	merged, ok := besideHeadGPU(&actionrun.GPURequest{Count: 1, Models: []string{"A100", "H100"}}, &actionrun.GPURequest{Count: 1, Models: []string{"nvidia a100"}})
	if !ok || !slices.Equal(merged.Models, []string{"nvidia a100"}) || merged.Count != 2 {
		t.Fatalf("merged = %+v, ok = %v", merged, ok)
	}
	merged, ok = besideHeadGPU(&actionrun.GPURequest{Count: 1, Models: []string{"a100"}}, &actionrun.GPURequest{Count: 1, Models: []string{"A100"}})
	if !ok || len(merged.Models) != 1 {
		t.Fatalf("one model when both name it: %+v", merged)
	}
	if _, ok := besideHeadGPU(&actionrun.GPURequest{Count: 1, Models: []string{"A100"}}, &actionrun.GPURequest{Count: 1, Models: []string{"A1000"}}); ok {
		t.Fatal("A100 and A1000 have no model in common")
	}
}
