package roomworkloads

import (
	"slices"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (n *mediaNodes) loadMetrics(workerID string) bool {
	if n == nil || n.dispatcher == nil {
		return false
	}
	observation, ok := n.dispatcher.WorkerObservation(workerID)
	return ok && observation.Media != nil && slices.Contains(observation.Media.Features, contracts.MediaWorkerFeatureLoadMetrics)
}

func (n *mediaNodes) coreReadsLoadMetrics() bool { return n != nil && n.coreLoadMetrics.Load() }

func (m *Manager) SetCoreReadsLoadMetrics(reads bool) { m.mediaNodes.coreLoadMetrics.Store(reads) }
