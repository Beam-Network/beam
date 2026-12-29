package runs

import (
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func TestShardRequestCountsUnitsInMemoryOnGPUSeats(t *testing.T) {
	const gib = int64(1) << 30
	shard := &runcontrol.OfferShard{Shard: 0, Range: [2]int64{0, 24}, Bytes: 3 * gib}

	cpu, cpuGPU := shardRequest(runcontrol.ResourceRequest{MemoryBytes: 1536 << 20, ScratchBytes: gib}, shard)
	if cpu.MemoryBytes != 1536<<20+3*gib || cpuGPU != nil {
		t.Fatalf("CPU seat: memory %d, gpu %v", cpu.MemoryBytes, cpuGPU)
	}

	offer := runcontrol.ResourceRequest{MemoryBytes: 1536 << 20, ScratchBytes: gib, GPU: &actionrun.GPURequest{Count: 2, MinVRAMBytes: gib}}
	gpuSeat, gpu := shardRequest(offer, shard)
	if gpuSeat.MemoryBytes != 1536<<20+3*gib {
		t.Fatalf("GPU seat memory %d, want the role's plus the units' bytes", gpuSeat.MemoryBytes)
	}
	if gpu == nil || gpu.MinVRAMBytes != 3*gib/2 || gpuSeat.GPU.MinVRAMBytes != 3*gib/2 {
		t.Fatalf("GPU seat VRAM %+v, want 1.5 GiB per card", gpu)
	}
	if offer.MemoryBytes != 1536<<20 || offer.GPU.MinVRAMBytes != gib {
		t.Fatalf("the offer's resources changed: %+v %+v", offer, offer.GPU)
	}

	plain, plainGPU := shardRequest(offer, nil)
	if plain.MemoryBytes != 1536<<20 || plainGPU != offer.GPU {
		t.Fatalf("unsharded seat: %+v", plain)
	}
}
