package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var errControlClosed = errors.New("BeamCore orchestrator control is not configured")

type Plane struct {
	workloads *roomworkloads.Manager

	control atomic.Pointer[session.Control]
}

var (
	_ session.Plane                  = (*Plane)(nil)
	_ roomworkloads.MediaOfferSource = (*Plane)(nil)
)

func New(workloads *roomworkloads.Manager) (*Plane, error) {
	if workloads == nil {
		return nil, errors.New("the media plane needs the room workload manager")
	}
	return &Plane{workloads: workloads}, nil
}

func (p *Plane) Routes() []session.Route {
	routes := []session.Route{
		{Type: contracts.RoomWorkloadOffer, Family: session.FamilyMedia, Kinds: []domain.Kind{domain.KindRoomMedia},
			Offer: true, Queued: true},
		{Type: contracts.RoomWorkloadCancel, Family: session.FamilyMedia, Kinds: []domain.Kind{domain.KindRoomMedia},
			Queued: true},
	}
	for _, messageType := range mediaControlFromRuntime {
		routes = append(routes, session.Route{Type: messageType, Family: session.FamilyMedia})
	}
	return routes
}

func (p *Plane) Handle(ctx context.Context, messageType string, payload []byte) error {
	switch messageType {
	case contracts.RoomWorkloadOffer:
		return p.workloads.Submit(ctx, payload)
	case contracts.RoomWorkloadCancel:
		var request contracts.RoomWorkloadCancelWire
		if err := decodeStrictRoomWire(payload, &request); err != nil {
			return err
		}
		return p.workloads.Cancel(ctx, request)
	case mediaTopologyUpdate, mediaCertResult:
		return p.handleMediaControl(messageType, payload)
	}
	return fmt.Errorf("unknown media message type %q", messageType)
}

func (p *Plane) Capabilities(family session.ControlFamily) []string {
	if family != session.FamilyMedia {
		return nil
	}
	var capabilities []string
	if p.workloads.CapabilityAvailable(domain.KindRoomMedia) {
		capabilities = append(capabilities, string(domain.KindRoomMedia))
	}
	if p.workloads.CapacityCapabilityAvailable(domain.KindRoomMedia, contracts.RoomMediaWebRTCCapability) {
		capabilities = append(capabilities, contracts.RoomMediaWebRTCCapability)
	}
	return append(capabilities, p.workloads.MediaCapabilities()...)
}

func (p *Plane) Open(ctx context.Context, control *session.Control) func() {
	if !control.Enabled() {
		return func() {}
	}
	p.control.Store(control)
	p.workloads.RegisterMediaOffers(p)
	mediaCtx, stopMedia := context.WithCancel(ctx)
	stopped := make(chan struct{}, 2)
	go func() {
		p.keepCapacityReports(mediaCtx, control)
		stopped <- struct{}{}
	}()
	go func() {
		p.workloads.ForwardMediaUpstream(mediaCtx, submitMediaControl(control), func(err error) bool {
			return transientMediaError(mediaCtx, err)
		})
		stopped <- struct{}{}
	}()
	return func() {
		stopMedia()
		<-stopped
		<-stopped
		p.workloads.RegisterMediaOffers(nil)
		p.control.Store(nil)
	}
}

func decodeStrictRoomWire(encoded []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("room workload wire message contains trailing JSON")
	}
	return nil
}
