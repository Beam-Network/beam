package compute

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/Beam-Network/beam/internal/registryauth"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	computelanes "github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	computerelay "github.com/Beam-Network/beam/internal/worker/planes/compute/relay"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	computeserve "github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	computeworkspace "github.com/Beam-Network/beam/internal/worker/planes/compute/workspace"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type Circuits interface {
	computeseat.ExchangeTransport
	computelanes.LaneCircuits
}

type Plane struct {
	Handlers []runtime.Handler

	Seats *computeseat.SeatHandler

	Lanes       *computelanes.SeatLanes
	ServeMounts *computeserve.ServeMounts

	GPUGate *computehost.GPUGate

	Server, Relayed *roomworkloads.DirectServer

	stop    context.CancelFunc
	closers []func() error
}

func (p *Plane) Close() error {
	if p == nil {
		return nil
	}
	if p.stop != nil {
		p.stop()
	}
	var errs []error
	for index := len(p.closers) - 1; index >= 0; index-- {
		errs = append(errs, p.closers[index]())
	}
	return errors.Join(errs...)
}

func Build(config Config, circuits Circuits) (*Plane, error) {
	if err := config.Check(); err != nil {
		return nil, err
	}

	registryAuth, err := registryauth.Load(config.Action.ActionRegistryAuthFile, os.Getenv(registryauth.Environment))
	if err != nil {
		return nil, err
	}
	_ = os.Unsetenv(registryauth.Environment)
	if hosts := registryAuth.Hosts(); len(hosts) > 0 {
		log.Printf("compute plane: registry credentials for image pulls: %s", strings.Join(hosts, ", "))
	}
	actionConfig := subsystem.ActionConfig(config.Action)
	actionConfig.RegistryAuth = registryAuth
	ctx, stop := context.WithCancel(context.Background())
	plane := &Plane{stop: stop}
	fail := func(err error) (*Plane, error) {
		_ = plane.Close()
		return nil, err
	}
	if actionConfig.GPUCount > 0 {

		plane.GPUGate = computehost.StartGPUGate(ctx, actionConfig.OCIBinary, actionConfig.GPULockDirectory, actionConfig.GPUCount, log.Printf)
		actionConfig.GPUGate = plane.GPUGate
	}

	computeseat.StartModelCache(ctx, actionConfig)
	plane.Lanes, err = computelanes.NewSeatLanes(actionConfig.ScratchRoot, config.NodeID,
		func() computelanes.LaneCircuits {
			if circuits == nil {
				return nil
			}
			return circuits
		},
		computelanes.NewSeatDirectories(actionConfig.HTTPClient, actionConfig.RegistryHosts))
	if err != nil {
		return fail(err)
	}
	var handlers []runtime.Handler
	switch {
	case config.Listener():

		server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{
			ListenAddress: config.ListenAddress, AdvertiseURL: config.AdvertiseURL})
		if err := server.Listen(); err != nil {
			return fail(fmt.Errorf("run-addr: %w", err))
		}
		plane.closers = append(plane.closers, server.Close)
		plane.Server = server
		plane.Lanes.AttachServer(server)
		if config.Action.ServeSeats {
			if plane.ServeMounts, err = computeserve.NewServeMounts(actionConfig.ScratchRoot, server); err != nil {
				return fail(err)
			}
		}
		if config.Relay {

			handlers = append(handlers, computerelay.NewRelayHandler(server))
		}
		if config.Workspace {
			handlers = append(handlers, computeworkspace.NewWorkspaceHandler(actionConfig.ScratchRoot, server))
		}
	case config.Relayed:

		relayed := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{Relayed: true})
		plane.closers = append(plane.closers, relayed.Close)
		plane.Relayed = relayed
		if config.Action.ServeSeats {
			if plane.ServeMounts, err = computeserve.NewServeMounts(actionConfig.ScratchRoot, relayed); err != nil {
				return fail(err)
			}
		}
		if config.Workspace {
			handlers = append(handlers, computeworkspace.NewWorkspaceHandler(actionConfig.ScratchRoot, relayed))
		}
		handlers = append(handlers, computerelay.NewServeBackHandler(relayed))
	}
	seatConfig := computeseat.SeatConfig{Config: actionConfig,
		Transport: func() computeseat.ExchangeTransport {
			if circuits == nil {
				return nil
			}
			return circuits
		},
		Lanes: func() computelanes.LaneHost { return plane.Lanes }}
	if plane.ServeMounts != nil {
		seatConfig.ServeMounts = func() computeserve.ServeMounter { return plane.ServeMounts }
	}
	if plane.Seats, err = computeseat.NewSeatHandler(seatConfig); err != nil {
		return fail(err)
	}

	var seats runtime.Handler = plane.Seats
	if plane.GPUGate != nil {
		seats = gpuHold{SeatHandler: plane.Seats, gate: plane.GPUGate}
	}
	plane.Handlers = append(handlers, seats)
	return plane, nil
}

func Kinds(config Config) []domain.Kind {
	var kinds []domain.Kind
	switch {
	case config.Listener():
		if config.Relay {
			kinds = append(kinds, domain.KindRunRelay)
		}
		if config.Workspace {
			kinds = append(kinds, domain.KindRunWorkspace)
		}
	case config.Relayed:
		if config.Workspace {
			kinds = append(kinds, domain.KindRunWorkspace)
		}
		kinds = append(kinds, domain.KindRunServeBack)
	}
	return append(kinds, domain.KindRunSeat)
}
