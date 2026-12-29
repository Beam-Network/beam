package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	tunneladapter "github.com/Beam-Network/beam/internal/workload/adapters/tunnel"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type TunnelMessage struct {
	EventID        string                        `json:"event_id"`
	Type           string                        `json:"type"`
	Assignment     *tunneladapter.Assignment     `json:"assignment,omitempty"`
	RoomAssignment *tunneladapter.RoomAssignment `json:"room_assignment,omitempty"`
}

type TunnelResult struct {
	Type       string            `json:"type"`
	EventID    string            `json:"event_id"`
	WorkloadID string            `json:"workload_id"`
	AttemptID  string            `json:"attempt_id"`
	WorkerID   string            `json:"worker_id"`
	Status     string            `json:"status"`
	Outputs    map[string]string `json:"outputs,omitempty"`
	Error      string            `json:"error,omitempty"`
}

type TunnelConnector struct {
	config        session.NATSConfig
	orchestrator  *dispatch.Service
	nats          atomic.Pointer[session.NATSConnection]
	rooms         *roomtransfer.Service
	roomWorkloads *roomworkloads.Manager
	health        *session.SessionHealth

	withdrawn atomic.Bool

	onPanic atomic.Pointer[func(error)]
}

var errTunnelSessionClosed = errors.New("the Tunnel NATS session is not open")

func (s *TunnelConnector) AttachRoomWorkloads(service *roomworkloads.Manager) {
	s.roomWorkloads = service
}

func NewTunnelConnector(config session.NATSConfig, orchestrator *dispatch.Service, rooms ...*roomtransfer.Service) (*TunnelConnector, error) {
	if orchestrator == nil {
		return nil, errors.New("Orchestrator orchestration service is required")
	}
	if config.Name == "" {
		config.Name = "beam-orchestrator-tunnel"
	}
	if config.ResultSubject == "" {
		return nil, errors.New("Tunnel result NATS subject is required")
	}
	connector := &TunnelConnector{config: config, orchestrator: orchestrator, health: session.NewSessionHealth("Tunnel")}
	if len(rooms) > 0 {
		connector.rooms = rooms[0]
		if connector.rooms != nil && config.ProvisionSubject == "" {
			return nil, errors.New("Tunnel provisioning NATS subject is required for room transfers")
		}
	}
	return connector, nil
}

func (s *TunnelConnector) Run(ctx context.Context) error {
	if err := session.CheckNATSConfig(s.config); err != nil {
		return fmt.Errorf("%s: %w", s.config.Name, err)
	}
	if s.config.TaskSubject == "" {
		return fmt.Errorf("%s: the Tunnel task subject is required", s.config.Name)
	}
	session.RunSessions(ctx, s.health, s.runSession)
	return nil
}

func (s *TunnelConnector) Session() session.SessionStatus { return s.health.Snapshot() }

func (s *TunnelConnector) runSession(ctx context.Context, opened func()) error {
	connection, err := session.ConnectNATS(s.config)
	if err != nil {
		return err
	}
	s.nats.Store(connection)
	s.orchestrator.RegisterSink(dispatch.SourceTunnel, s)
	releaseProvisioners := s.claimProvisioners()
	defer func() {
		s.orchestrator.RegisterSink(dispatch.SourceTunnel, nil)
		releaseProvisioners()
		s.nats.Store(nil)
		connection.Close()
	}()
	if s.rooms != nil {
		s.rooms.Replay(ctx)
	}
	if s.roomWorkloads != nil {
		s.roomWorkloads.Replay(ctx)
	}
	s.orchestrator.ReplayResults(ctx)
	return connection.Consume(ctx, s.handle, opened)
}

func (s *TunnelConnector) session() (*session.NATSConnection, error) {
	if connection := s.nats.Load(); connection != nil {
		return connection, nil
	}
	return nil, errTunnelSessionClosed
}

func (s *TunnelConnector) claimProvisioners() (release func()) {
	var ownsRooms, ownsRoomWorkloads bool
	if s.rooms != nil {
		ownsRooms = s.rooms.ReplaceProvisioner(nil, s)
	}
	if s.roomWorkloads != nil {
		ownsRoomWorkloads = s.roomWorkloads.ReplaceProvisioner(nil, s)
	}
	if (s.rooms != nil && !ownsRooms) || (s.roomWorkloads != nil && !ownsRoomWorkloads) {
		log.Printf("%s: room intents keep the configured room tunnel coordinator, not the Tunnel NATS connector", s.config.Name)
	}
	return func() {
		if ownsRooms {
			s.rooms.ReplaceProvisioner(s, nil)
		}
		if ownsRoomWorkloads {
			s.roomWorkloads.ReplaceProvisioner(s, nil)
		}
	}
}

func (s *TunnelConnector) Redeem(ctx context.Context, request roomtransfer.RedeemRequest) (contracts.TunnelLease, error) {
	payload, err := json.Marshal(struct {
		Type string `json:"type"`
		roomtransfer.RedeemRequest
	}{Type: "room_tunnel_lease_redeem", RedeemRequest: request})
	if err != nil {
		return contracts.TunnelLease{}, err
	}
	connection, err := s.session()
	if err != nil {
		return contracts.TunnelLease{}, err
	}
	response, err := connection.Request(ctx, s.config.ProvisionSubject, payload)
	if err != nil {
		return contracts.TunnelLease{}, err
	}
	var result struct {
		Accepted     bool                  `json:"accepted"`
		Acknowledged bool                  `json:"acknowledged"`
		Lease        contracts.TunnelLease `json:"lease"`
		Reason       string                `json:"reason"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return contracts.TunnelLease{}, err
	}
	if !result.Accepted && !result.Acknowledged {
		return contracts.TunnelLease{}, errors.New(session.Fallback(result.Reason, "Tunnel coordinator rejected room lease intent"))
	}
	return result.Lease, nil
}

var _ roomtransfer.Provisioner = (*TunnelConnector)(nil)
var _ roomworkloads.Provisioner = (*TunnelConnector)(nil)

func (s *TunnelConnector) RedeemRoomPath(ctx context.Context, request contracts.RoomPathRedemptionRequest) (contracts.RoomPathLease, error) {
	payload, err := json.Marshal(struct {
		Type          string `json:"type"`
		SchemaVersion string `json:"schema_version"`
		contracts.RoomPathRedemptionRequest
	}{Type: "room_workload_path_redeem", SchemaVersion: contracts.RoomWorkloadSchema, RoomPathRedemptionRequest: request})
	if err != nil {
		return contracts.RoomPathLease{}, err
	}
	connection, err := s.session()
	if err != nil {
		return contracts.RoomPathLease{}, err
	}
	response, err := connection.Request(ctx, s.config.ProvisionSubject, payload)
	if err != nil {
		return contracts.RoomPathLease{}, err
	}
	var result struct {
		Admitted bool                    `json:"admitted"`
		Accepted bool                    `json:"accepted"`
		Lease    contracts.RoomPathLease `json:"lease"`
		Reason   string                  `json:"reason"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return contracts.RoomPathLease{}, err
	}
	if !result.Admitted && !result.Accepted {
		return contracts.RoomPathLease{}, errors.New(session.Fallback(result.Reason, "Tunnel rejected room workload path"))
	}
	return result.Lease, nil
}

var errRoomsWithdrawn = errors.New("room assignment not taken: the rooms plane of this orchestrator is not ready")

func (s *TunnelConnector) SetRoomsAvailable(available bool) { s.withdrawn.Store(!available) }

func (s *TunnelConnector) OnPanic(handler func(error)) {
	if handler == nil {
		s.onPanic.Store(nil)
		return
	}
	s.onPanic.Store(&handler)
}

func (s *TunnelConnector) handle(ctx context.Context, encoded []byte) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("Tunnel message handler panicked: %v", value)
			log.Printf("ERROR %v\n%s", err, debug.Stack())
			if handler := s.onPanic.Load(); handler != nil {
				(*handler)(err)
			}
		}
	}()
	return s.handleMessage(ctx, encoded)
}

func (s *TunnelConnector) handleMessage(ctx context.Context, encoded []byte) error {
	var message TunnelMessage
	if err := json.Unmarshal(encoded, &message); err != nil {
		return err
	}
	identity := domain.Identity{}
	var spec domain.Spec
	var err error
	switch message.Type {
	case "tunnel_assignment":
		if message.Assignment == nil {
			return errors.New("Tunnel assignment payload is missing")
		}
		spec, err = tunneladapter.ToWorkload(*message.Assignment, identity)
	case "room_assignment":
		if s.withdrawn.Load() {
			return errRoomsWithdrawn
		}
		if message.RoomAssignment == nil {
			return errors.New("room assignment payload is missing")
		}
		spec, err = tunneladapter.ToRoomWorkload(*message.RoomAssignment, identity)
	default:
		return errors.New("Tunnel NATS message must contain tunnel_assignment or room_assignment")
	}
	if err != nil {
		return err
	}
	externalID := message.EventID
	if externalID == "" {
		externalID = spec.AttemptID
	}
	_, err = s.orchestrator.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceTunnel,
		ExternalID: externalID, Spec: spec})
	return err
}

func (s *TunnelConnector) DeliverResult(ctx context.Context, record dispatch.Record, result domain.Result) error {
	status := "failed"
	if result.State == domain.StateCompleted {
		status = "completed"
	} else if result.State == domain.StateCancelled || result.State == domain.StateExpired {
		status = "cancelled"
	}
	payload, err := json.Marshal(TunnelResult{Type: "assignment_result", EventID: record.ExternalID,
		WorkloadID: result.WorkloadID, AttemptID: result.AttemptID, WorkerID: record.WorkerID,
		Status: status, Outputs: result.Outputs, Error: result.ErrorMessage})
	if err != nil {
		return err
	}
	connection, err := s.session()
	if err != nil {
		return err
	}
	return session.Acknowledged(ctx, connection, s.config.ResultSubject, payload, "Tunnel coordinator")
}
