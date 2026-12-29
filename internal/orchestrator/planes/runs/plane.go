package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type Plane struct {
	exchange ExchangeSessionHandler
}

var _ session.Plane = (*Plane)(nil)

func NewPlane(exchange ExchangeSessionHandler) *Plane { return &Plane{exchange: exchange} }

var exchangeKinds = []domain.Kind{ExchangeSessionKind, WorkspaceLegKind}

func (p *Plane) Routes() []session.Route {
	return []session.Route{
		{Type: contracts.RoomWorkloadOffer, Family: session.FamilyRunExchange, Kinds: exchangeKinds, Offer: true},
		{Type: contracts.RoomWorkloadCancel, Family: session.FamilyRunExchange, Kinds: exchangeKinds},
	}
}

func (p *Plane) Handle(ctx context.Context, messageType string, encoded []byte) error {
	payload, err := session.DecodePayload(encoded, messageType)
	if err != nil {
		return err
	}
	var envelope struct {
		Kind domain.Kind `json:"kind"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return err
	}
	cancel := messageType == contracts.RoomWorkloadCancel
	switch {
	case envelope.Kind == WorkspaceLegKind && cancel:
		go p.exchange.HandleWorkspaceCancel(ctx, payload)
	case envelope.Kind == WorkspaceLegKind:
		go p.exchange.HandleWorkspaceOffer(ctx, payload)
	case envelope.Kind == ExchangeSessionKind && cancel:
		go p.exchange.HandleExchangeCancel(ctx, payload)
	case envelope.Kind == ExchangeSessionKind:
		go p.exchange.HandleExchangeOffer(ctx, payload)
	default:
		return fmt.Errorf("room workload kind %q is not a run exchange kind", envelope.Kind)
	}
	return nil
}

func (p *Plane) Capabilities(session.ControlFamily) []string { return nil }

func (p *Plane) Open(_ context.Context, control *session.Control) func() {
	if control.Enabled() {
		p.exchange.SetRoomWorkloadReporter(controlReporter{control: control})
	}
	return func() { p.exchange.SetRoomWorkloadReporter(nil) }
}

type controlReporter struct {
	control *session.Control
}

func (reporter controlReporter) ReportRoomWorkload(ctx context.Context, messageType string, payload any) error {
	return reporter.control.Request(ctx, messageType, payload)
}

const withdrawnDetail = "the runs plane of this orchestrator is not ready"

func (a *ActionConnector) SetRunsAvailable(available bool) {
	if a.run != nil && a.run.setWithdrawn(!available) {
		a.signalCapacity()
	}
}

func (a *ActionConnector) RunsAvailable() bool { return a.run != nil && !a.run.isWithdrawn() }

func (a *ActionConnector) RunFeatures() []string {
	if a.run == nil {
		return nil
	}
	return a.capabilityReport(time.Now().UTC()).Features
}

func (r *RunConnector) setWithdrawn(withdrawn bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := r.withdrawn != withdrawn
	r.withdrawn = withdrawn
	return changed
}

func (r *RunConnector) isWithdrawn() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.withdrawn
}

func (r *RunConnector) takeSeatOffer(ctx context.Context, offer *runcontrol.SeatOffer) {
	if !r.refusesSeatOffer(offer) {
		r.handleSeatOffer(ctx, offer)
		return
	}
	if expires, err := time.Parse(time.RFC3339Nano, offer.OfferExpiresAt); err == nil && !time.Now().Before(expires) {
		log.Printf("ignore expired seat offer %s", offer.OfferID)
		return
	}
	detail := withdrawnDetail
	r.logRejection(offer, "no_capacity", detail, time.Now())
	value, err := r.request(ctx, "seat_offer_rejected", runcontrol.SeatOfferRejected{Header: runHeader("seat_offer_rejected"),
		RunID: offer.RunID, OfferID: offer.OfferID, Reason: "no_capacity", Detail: &detail})
	if err != nil {
		log.Printf("reject seat offer %s: %v", offer.OfferID, err)
	} else if ack := value.(*runcontrol.SeatOfferRejectedAck); !ack.Accepted {
		log.Printf("seat offer %s rejection refused: %s", offer.OfferID, ack.Error.Code)
	}
}

func (r *RunConnector) refusesSeatOffer(offer *runcontrol.SeatOffer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.withdrawn {
		return false
	}
	for _, entry := range offer.Seats {
		if seat, ok := r.seats[runSeatKey(offer.RunID, entry.SeatID)]; !ok || seat.offerID != offer.OfferID {
			return true
		}
	}
	return len(offer.Seats) == 0
}

func (r *RunConnector) takeRelayOffer(ctx context.Context, offer *runcontrol.RelayOffer) {
	r.mu.Lock()
	refused := r.withdrawn && r.relays[offer.RelayID] == nil
	r.mu.Unlock()
	if refused {
		r.rejectRelay(ctx, offer, "no_capacity", withdrawnDetail)
		return
	}
	r.handleRelayOffer(ctx, offer)
}
