package roommedia

import (
	"context"
	"crypto/rand"
	"log"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

const incarnationIDBytes = 16

const incarnationEventWait = 5 * time.Second

func newIncarnationID() string {
	random := make([]byte, incarnationIDBytes)
	_, _ = rand.Read(random)
	return mediacontracts.B64URL(random)
}

func (h *Handler) nodeIncarnation() bool {
	if fleet, ok := h.config.Fleet.(interface{ NodeIncarnation() bool }); ok {
		return fleet.NodeIncarnation()
	}
	return false
}

func (n *Node) announceIncarnation(ctx context.Context) {
	if !n.handler.nodeIncarnation() {
		return
	}
	id := newIncarnationID()
	n.emitSessionEvent(ctx, &mediacontracts.NodeStartedBody{Kind: "node_started", IncarnationID: id}, incarnationEventWait)
	log.Printf("room media %s: node process started (incarnation %s)", n.details.NodeID, id)
}
