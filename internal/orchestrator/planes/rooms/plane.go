package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type Plane struct {
	rooms     *roomtransfer.Service
	workloads *roomworkloads.Manager

	control atomic.Pointer[session.Control]

	jobs atomic.Pointer[sessionJobs]
}

type sessionJobs struct {
	ctx     context.Context
	control *session.Control
	mu      sync.Mutex
	stopped bool
	group   sync.WaitGroup
}

func (j *sessionJobs) start(plane session.Plane, messageType string, work func(context.Context)) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.stopped {
		return false
	}
	j.group.Add(1)
	go func() {
		defer j.group.Done()
		defer j.control.RecoverPanic(plane, messageType)
		work(j.ctx)
	}()
	return true
}

func (j *sessionJobs) stop(cancel context.CancelFunc) {
	j.mu.Lock()
	j.stopped = true
	j.mu.Unlock()
	cancel()
	j.group.Wait()
}

var (
	_ session.Plane           = (*Plane)(nil)
	_ session.Starter         = (*Plane)(nil)
	_ roomtransfer.ResultSink = (*Plane)(nil)
)

func New(rooms *roomtransfer.Service, workloads *roomworkloads.Manager) *Plane {
	return &Plane{rooms: rooms, workloads: workloads}
}

func (p *Plane) Routes() []session.Route {
	var routes []session.Route
	if p.rooms != nil {
		routes = append(routes,
			session.Route{Type: "room_task_offer_batch", Family: session.FamilyRoomTransfers, Offer: true},
			session.Route{Type: "room_task_cancel", Family: session.FamilyRoomTransfers},
			session.Route{Type: "room_lane_lease_update", Family: session.FamilyRoomTransfers})
	}
	if p.workloads != nil {
		routes = append(routes,
			session.Route{Type: contracts.RoomWorkloadOffer, Family: session.FamilyRoomWorkloads, Offer: true, Queued: true},
			session.Route{Type: contracts.RoomWorkloadCancel, Family: session.FamilyRoomWorkloads, Queued: true})
	}
	return routes
}

func (p *Plane) Handle(ctx context.Context, messageType string, payload []byte) error {
	switch messageType {
	case "room_task_offer_batch":
		return p.handleOffer(ctx, payload)
	case "room_task_cancel":
		return p.handleCancel(ctx, payload)
	case "room_lane_lease_update":
		return p.handleLeaseUpdate(ctx, payload)
	case contracts.RoomWorkloadOffer:
		return p.handleRoomWorkload(ctx, payload, false)
	case contracts.RoomWorkloadCancel:
		return p.handleRoomWorkload(ctx, payload, true)
	}
	return fmt.Errorf("unknown rooms message type %q", messageType)
}

func (p *Plane) Capabilities(family session.ControlFamily) []string {
	var capabilities []string
	switch family {
	case session.FamilyRoomTransfers:
		e2ee, storage := p.rooms.CapabilityAvailable(), p.rooms.StorageCapabilityAvailable()
		if e2ee || storage {
			capabilities = append(capabilities, contracts.RoomTransferCapability)
		}
		if e2ee {
			capabilities = append(capabilities, contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability)
		}
		if storage {
			capabilities = append(capabilities, contracts.RoomStorageCapability)
		}
		if (e2ee || storage) && p.rooms.LeaseRenewalAvailable() {
			capabilities = append(capabilities, contracts.RoomTransferLeaseRenewalCapability)
		}
		if (e2ee || storage) && p.rooms.StreamRelayAvailable() {
			capabilities = append(capabilities, contracts.RoomTransferStreamRelayCapability)
		}
	case session.FamilyRoomWorkloads:
		for _, kind := range []domain.Kind{domain.KindRoomDatagram, domain.KindRoomMessage, domain.KindRoomCommand,
			domain.KindRoomStream, domain.KindRoomNet} {
			if p.workloads.CapabilityAvailable(kind) {
				capabilities = append(capabilities, string(kind))
			}
		}
		if p.workloads.CapacityCapabilityAvailable(domain.KindRoomMessage, contracts.RoomMessageDirectCapability) {
			capabilities = append(capabilities, contracts.RoomMessageDirectCapability)
		}
		if p.workloads.CapacityCapabilityAvailable(domain.KindRoomStream, contracts.RoomStreamDirectCapability) {
			capabilities = append(capabilities, contracts.RoomStreamDirectCapability)
		}
		if p.workloads.CapacityCapabilityAvailable(domain.KindRoomNet, contracts.RoomNetDirectCapability) {
			capabilities = append(capabilities, contracts.RoomNetDirectCapability)
		}
	}
	return capabilities
}

func (p *Plane) Start() func() {
	if p.rooms == nil {
		return func() {}
	}
	p.rooms.RegisterSink(p)
	return func() { p.rooms.RegisterSink(nil) }
}

func (p *Plane) Open(ctx context.Context, control *session.Control) func() {
	p.control.Store(control)
	jobsCtx, stopJobs := context.WithCancel(ctx)
	jobs := &sessionJobs{ctx: jobsCtx, control: control}
	p.jobs.Store(jobs)
	if p.workloads != nil {
		p.workloads.RegisterSink(workloadSink{control: control})
	}
	if p.rooms != nil {
		go p.rooms.Replay(ctx)
	}
	if p.workloads != nil && !control.Enabled() {
		p.workloads.Replay(ctx)
	}
	return func() {
		p.jobs.CompareAndSwap(jobs, nil)
		jobs.stop(stopJobs)
		if p.workloads != nil {
			p.workloads.RegisterSink(nil)
		}
		p.control.Store(nil)
	}
}

func (p *Plane) handleOffer(ctx context.Context, encoded []byte) error {
	payload, err := session.DecodePayload(encoded, "room_task_offer_batch")
	if err != nil {
		return err
	}
	var batch contracts.RoomTaskOfferBatch
	if err := json.Unmarshal(payload, &batch); err != nil {
		return err
	}
	if err := p.rooms.Accept(batch); err != nil {
		return err
	}
	p.beside(ctx, "room_task_offer_batch", func(ctx context.Context) {
		if err := p.rooms.Submit(ctx, batch); err != nil {
			log.Printf("room transfer offer %s: %v", batch.BatchID, err)
		}
	})
	return nil
}

func (p *Plane) handleLeaseUpdate(ctx context.Context, encoded []byte) error {
	payload, err := session.DecodePayload(encoded, "room_lane_lease_update")
	if err != nil {
		return err
	}
	var update contracts.RoomLaneLeaseUpdate
	if err := json.Unmarshal(payload, &update); err != nil {
		return err
	}
	p.beside(ctx, "room_lane_lease_update", func(ctx context.Context) {
		if err := p.rooms.ExtendLease(ctx, update); err != nil {
			log.Printf("ignore BeamCore room lane lease update: %v", err)
		}
	})
	return nil
}

func (p *Plane) beside(ctx context.Context, messageType string, work func(context.Context)) {
	if jobs := p.jobs.Load(); jobs != nil && jobs.start(p, messageType, work) {
		return
	}
	work(ctx)
}

func (p *Plane) handleCancel(ctx context.Context, encoded []byte) error {
	payload, err := session.DecodePayload(encoded, "room_task_cancel")
	if err != nil {
		return err
	}
	var request contracts.RoomTaskCancel
	if err := json.Unmarshal(payload, &request); err != nil {
		return err
	}
	return p.rooms.Cancel(ctx, request)
}

func (p *Plane) SubmitRoomTaskResult(ctx context.Context, result contracts.RoomTaskResult) error {
	control := p.control.Load()
	if !control.Enabled() {
		return errors.New("BeamCore room control is not configured")
	}
	return submitRoomTaskResult(ctx, control, result)
}

func submitRoomTaskResult(ctx context.Context, control *session.Control, result contracts.RoomTaskResult) error {
	reply, err := control.RequestReply(ctx, "room_task_result", result)
	if err != nil {
		return err
	}
	var acknowledgement struct {
		Received bool   `json:"received"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(reply, &acknowledgement); err != nil {
		return err
	}
	if !acknowledgement.Received && acknowledgement.Reason != "transfer_not_found" {
		err := fmt.Errorf("BeamCore rejected room_task_result: %s", session.Fallback(acknowledgement.Reason, "not received"))
		if acknowledgement.Reason == "stale_attempt" || acknowledgement.Reason == "invalid_room_task_result_payload" {
			return dispatch.TerminalDelivery(err)
		}
		return err
	}
	return nil
}
