package measure

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func fourGPUs() *GPUProbe {
	probe := &GPUProbe{Probed: true}
	for index := range 4 {
		probe.GPUs = append(probe.GPUs, domain.GPUDevice{Index: index, Model: "NVIDIA L4", VRAMBytes: 24 << 30})
	}
	return probe
}

func TestGPUAutoStopsBeforeTheMediaGPUs(t *testing.T) {
	for _, test := range []struct {
		media []int
		want  int64
	}{{nil, 4}, {[]int{3}, 3}, {[]int{2, 3}, 2}, {[]int{0}, 0}} {
		resources, _ := Declare(nil, fourGPUs(), Flags{GPUAuto: true, MediaGPUs: test.media}, domain.Resources{}, time.Now(), nil)
		if resources.GPUCount != test.want {
			t.Fatalf("auto with --media-gpus %v declared %d GPUs, want %d", test.media, resources.GPUCount, test.want)
		}
		if test.want > 0 && (resources.GPUModel != "NVIDIA L4" || resources.GPUVRAMBytes != 24<<30) {
			t.Fatalf("auto with --media-gpus %v: model %q VRAM %d", test.media, resources.GPUModel, resources.GPUVRAMBytes)
		}
	}

	count := int64(4)
	resources, _ := Declare(nil, fourGPUs(), Flags{GPUCount: &count, MediaGPUs: []int{3}}, domain.Resources{}, time.Now(), nil)
	if resources.GPUCount != 4 {
		t.Fatalf("an explicit --gpu-count 4 declared %d", resources.GPUCount)
	}
}
