package transfers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	beamcoreadapter "github.com/Beam-Network/beam/internal/workload/adapters/beamcore"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var errControlClosed = errors.New("BeamCore orchestrator control is not configured")

type Plane struct {
	tasks  *dispatch.Service
	relays StorageProbeRelayLink

	control atomic.Pointer[session.Control]
}

var (
	_ session.Plane       = (*Plane)(nil)
	_ dispatch.ResultSink = (*Plane)(nil)
)

func New(tasks *dispatch.Service, relays StorageProbeRelayLink) (*Plane, error) {
	if tasks == nil {
		return nil, errors.New("Orchestrator orchestration service is required")
	}
	return &Plane{tasks: tasks, relays: relays}, nil
}

func (p *Plane) Routes() []session.Route {
	routes := []session.Route{
		{Type: "task_offer_batch", Family: session.FamilyTransfers, Offer: true},
		{Type: "task_offer_batch_cancel", Family: session.FamilyTransfers},
	}
	if p.relays != nil {
		routes = append(routes,
			session.Route{Type: contracts.StorageProbeRelayOpenType, Family: session.FamilyStorageProbeRelay, Offer: true,
				Relay: true, Refuse: p.refuseRelayOpen},
			session.Route{Type: contracts.StorageProbeRelayDataType, Family: session.FamilyStorageProbeRelay, Relay: true},
			session.Route{Type: contracts.StorageProbeRelayCloseType, Family: session.FamilyStorageProbeRelay, Relay: true})
	}
	return routes
}

func (p *Plane) Handle(ctx context.Context, messageType string, encoded []byte) error {
	switch messageType {
	case "task_offer_batch":
		return p.handleTaskOfferBatch(ctx, encoded)
	case "task_offer_batch_cancel":
		return p.handleTaskOfferBatchCancel(ctx, encoded)
	case contracts.StorageProbeRelayOpenType, contracts.StorageProbeRelayDataType, contracts.StorageProbeRelayCloseType:
		return p.handleStorageProbeRelayMessage(messageType, encoded, time.Now())
	}
	return fmt.Errorf("unknown transfers message type %q", messageType)
}

func (p *Plane) Capabilities(family session.ControlFamily) []string {
	switch family {
	case session.FamilyTransfers:
		return p.transferCapabilities()
	case session.FamilyStorageProbeRelay:
		if p.relays != nil && p.relays.StorageProbeRelayAvailable() {
			return []string{contracts.StorageProbeRelayCapability}
		}
	}
	return nil
}

func (p *Plane) Open(ctx context.Context, control *session.Control) func() {
	p.control.Store(control)
	p.tasks.RegisterSink(dispatch.SourceBeamCore, p)
	relays := p.relays != nil && control.Enabled()
	if relays {
		p.relays.SetStorageProbeRelaySink(p.publishStorageProbeRelayEvent)
	}
	go p.tasks.ReplayResults(ctx)
	return func() {
		if relays {
			p.relays.SetStorageProbeRelaySink(nil)
		}
		p.tasks.RegisterSink(dispatch.SourceBeamCore, nil)
		p.control.Store(nil)
	}
}

func (p *Plane) DeliverResult(ctx context.Context, record dispatch.Record, result domain.Result) error {
	control := p.control.Load()
	if !control.Enabled() {
		return errControlClosed
	}
	return p.submitTaskResult(ctx, control, record, result)
}

func (p *Plane) transferCapabilities() []string {
	var capabilities []string
	if p.tasks.CapabilityAvailable(contracts.TransferMultipartCapability, beamcoreadapter.MultipartTransferResources()) {
		capabilities = append(capabilities, contracts.TransferMultipartCapability)
	}
	if p.tasks.CapabilityAvailable(contracts.TransferMultipartFanoutCapability, domain.Resources{MemoryBytes: 96 << 20, Connections: 9, Streams: 9}) {
		capabilities = append(capabilities, contracts.TransferMultipartFanoutCapability)
	}

	if p.tasks.CapabilityAvailable(contracts.TransferAuthenticatedPartCapability,
		beamcoreadapter.BufferedTransferResources(contracts.AuthenticatedPartProbeBytes)) {
		capabilities = append(capabilities, contracts.TransferAuthenticatedPartCapability)
	}
	if p.tasks.CapabilityAvailable(contracts.TransferSourceDigestCapability, beamcoreadapter.SourceDigestResources()) {
		capabilities = append(capabilities, contracts.TransferSourceDigestCapability)
	}
	return capabilities
}
