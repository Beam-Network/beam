package session

import (
	"context"
	"sync"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type handledMessage struct {
	messageType string
	payload     []byte
}

type fakePlane struct {
	routes       []Route
	capabilities map[ControlFamily][]string

	mu      sync.Mutex
	handled []handledMessage
	refused []handledMessage
	opened  int
	stopped int
}

func transferRoutes(plane *fakePlane, relays bool) []Route {
	routes := []Route{
		{Type: "task_offer_batch", Family: FamilyTransfers, Offer: true},
		{Type: "task_offer_batch_cancel", Family: FamilyTransfers},
	}
	if relays {
		routes = append(routes,
			Route{Type: contracts.StorageProbeRelayOpenType, Family: FamilyStorageProbeRelay, Offer: true, Relay: true,
				Refuse: func(payload []byte) {
					plane.mu.Lock()
					defer plane.mu.Unlock()
					plane.refused = append(plane.refused, handledMessage{contracts.StorageProbeRelayOpenType, payload})
				}},
			Route{Type: contracts.StorageProbeRelayDataType, Family: FamilyStorageProbeRelay, Relay: true},
			Route{Type: contracts.StorageProbeRelayCloseType, Family: FamilyStorageProbeRelay, Relay: true})
	}
	return routes
}

func newTransferPlane(relays bool) *fakePlane {
	plane := &fakePlane{capabilities: map[ControlFamily][]string{FamilyTransfers: {contracts.TransferMultipartCapability}}}
	plane.routes = transferRoutes(plane, relays)
	if relays {
		plane.capabilities[FamilyStorageProbeRelay] = []string{contracts.StorageProbeRelayCapability}
	}
	return plane
}

func (p *fakePlane) Routes() []Route { return p.routes }

func (p *fakePlane) Handle(_ context.Context, messageType string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handled = append(p.handled, handledMessage{messageType, payload})
	return nil
}

func (p *fakePlane) Capabilities(family ControlFamily) []string { return p.capabilities[family] }

func (p *fakePlane) Open(context.Context, *Control) func() {
	p.mu.Lock()
	p.opened++
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.stopped++
		p.mu.Unlock()
	}
}

func (p *fakePlane) count(messageType string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, message := range p.handled {
		if message.messageType == messageType {
			count++
		}
	}
	return count
}

func (p *fakePlane) refusals() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.refused)
}
