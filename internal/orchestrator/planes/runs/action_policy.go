package runs

import (
	"regexp"
	"slices"
	"strings"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type ActionPolicy struct {
	Runtimes             []string
	TrustLevels          []string
	MaxConcurrentActions int64

	ImagePullRegistries []string

	Serve bool

	ServeHubOrigins []string

	Site string

	CapacityCeiling actionrun.CapacityCeiling
	CapacityReport  string

	NoServeHeads bool

	CapacityTuning CapacityTuning
}

var localityLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

func (p ActionPolicy) workerLocality(observation orchestrator.WorkerObservation) runcontrol.SeatLocality {
	locality := runcontrol.SeatLocality{}
	if localityLabel.MatchString(p.Site) {
		locality.Site = p.Site
	}
	if localityLabel.MatchString(observation.Region) {
		locality.Region = observation.Region
	}
	return locality
}

func (p ActionPolicy) imagePull(sandbox contracts.ActionSandbox) bool {
	if sandbox.Runtime != "oci" {
		return false
	}
	_, host, _, err := contracts.OCIImageReference(sandbox.OCIImage)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(p.ImagePullRegistries, func(allowed string) bool {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		return allowed == "*" || allowed == host || (allowed == "index.docker.io" && host == "docker.io")
	})
}

func actionResources(cpuMillis, memoryBytes, scratchBytes, gpuCount int64) domain.Resources {
	if cpuMillis <= 0 {
		cpuMillis = 1000
	}
	return domain.Resources{CPUMillis: cpuMillis, MemoryBytes: memoryBytes, ScratchBytes: scratchBytes, GPUCount: gpuCount}
}

func (a *ActionConnector) maxConcurrent() int64 {
	if a.policy.MaxConcurrentActions > 0 {
		return a.policy.MaxConcurrentActions
	}
	workers := int64(0)
	for _, observation := range a.registry.Observations() {
		if slices.Contains(observation.Capabilities, runseat.Capability) {
			workers++
		}
	}
	return max(workers, 1)
}
