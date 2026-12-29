package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type BeamCoreConnector struct {
	config   NATSConfig
	planes   []Plane
	routes   *controlRoutes
	families *controlFamilies
	health   *sessionHealth

	control atomic.Pointer[Control]

	dial    func(context.Context, NATSConfig) (beamCoreTransport, error)
	running atomic.Bool

	onPanic atomic.Pointer[func(*PlanePanic)]
}

type beamCoreTransport interface {
	controlConnection() ControlConn
	consume(context.Context, func(context.Context, []byte) error, func()) error
	close()
}

func NewBeamCoreConnector(config NATSConfig) (*BeamCoreConnector, error) {
	if config.Name == "" {
		config.Name = "beam-orchestrator-beamcore"
	}
	return &BeamCoreConnector{config: config, routes: newControlRoutes(nil), families: newControlFamilies(),
		health: newSessionHealth("BeamCore control"),
		dial: func(ctx context.Context, config NATSConfig) (beamCoreTransport, error) {
			session, err := connectBeamCoreNATS(ctx, config)
			if err != nil {
				return nil, err
			}
			return session, nil
		}}, nil
}

func (s *BeamCoreConnector) AttachPlane(plane Plane) {
	s.planes = append(s.planes, plane)
	s.routes = newControlRoutes(s.planes)
}

func (s *BeamCoreConnector) handle(ctx context.Context, encoded []byte) error {
	var generic struct {
		Type string      `json:"type"`
		Kind domain.Kind `json:"kind"`
	}
	if err := json.Unmarshal(encoded, &generic); err != nil {
		return err
	}
	kind := func() domain.Kind { return generic.Kind }
	if generic.Type == contracts.RoomWorkloadSubmit || generic.Type == contracts.RoomWorkloadOffer {
		route := s.routes.route(contracts.RoomWorkloadOffer, kind, true)
		if route == nil {
			return errors.New("BeamCore generic room workload service is missing")
		}

		if !s.families.attached(route.Family) {
			return fmt.Errorf("BeamCore %s not taken: the %s family is detached", generic.Type, route.Family)
		}
		return handleRecovered(ctx, route.plane, contracts.RoomWorkloadOffer, encoded, s.reportPanic)
	}
	if generic.Type == contracts.RoomWorkloadCancel {
		route := s.routes.route(contracts.RoomWorkloadCancel, kind, true)
		if route == nil {
			return errors.New("BeamCore generic room workload service is missing")
		}
		return handleRecovered(ctx, route.plane, contracts.RoomWorkloadCancel, encoded, s.reportPanic)
	}

	return fmt.Errorf("unsupported BeamCore JetStream message type %q", generic.Type)
}
