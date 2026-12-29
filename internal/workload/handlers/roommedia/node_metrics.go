package roommedia

import (
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func (n *Node) currentLoad() *mediacontracts.NodeLoad {
	n.mu.Lock()
	load := n.load
	n.mu.Unlock()
	if load == nil {
		return nil
	}
	current := load()
	if !n.loadMetrics {
		current, _ = contracts.WithoutMediaNodeMetrics(current)
	}
	return &current
}
