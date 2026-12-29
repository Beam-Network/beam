package transfer

import (
	"context"
	"net/http"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	distributionhandler "github.com/Beam-Network/beam/internal/workload/handlers/distribution"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
	transferhandler "github.com/Beam-Network/beam/internal/workload/handlers/transfer"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type Options struct {
	HTTPClient *http.Client

	Circuits distributionhandler.Provider

	Subsystem *subsystem.Config
}

func Build(config Config, options Options) ([]runtime.Handler, error) {
	circuits := options.Circuits
	if circuits == nil && config.Distribute {
		transport, err := subsystem.NewControlCircuitTransport(config.ControlAddress, config.ControlToken)
		if err != nil {
			return nil, err
		}
		circuits = func() distributionhandler.Transport { return transport }
	}
	children := subsystem.Config{ControlAddress: config.ControlAddress, ControlToken: config.ControlToken}
	if options.Subsystem != nil {
		children = *options.Subsystem
	}
	var handlers []runtime.Handler
	add := func(handler runtime.Handler) error {
		if config.Process {
			isolated, err := subsystem.NewProcessHandler(handler, children)
			if err != nil {
				return err
			}
			handler = isolated
		}
		handlers = append(handlers, handler)
		return nil
	}
	if config.Multipart {
		if err := add(transferhandler.NewHandler(options.HTTPClient)); err != nil {
			return nil, err
		}
	}
	if config.SourceDigest {
		if err := add(transferhandler.NewSourceDigestHandler(nil)); err != nil {
			return nil, err
		}
	}
	if config.Distribute {
		if err := add(distributionhandler.NewHandler(circuits, nil)); err != nil {
			return nil, err
		}
	}
	return handlers, nil
}

func ServePlane(ctx context.Context, conn *planeapi.Conn, httpClient *http.Client) error {
	var config Config
	if err := planeapi.ReceiveConfig(conn, PlaneName, &config); err != nil {
		return err
	}
	if err := config.Check(); err != nil {
		return planeapi.Fail(conn, err)
	}
	handlers, err := Build(config, Options{HTTPClient: httpClient})
	if err != nil {
		return planeapi.Fail(conn, err)
	}
	plane := planeapi.Plane{Handlers: handlers}
	if config.Relay != nil {
		service, err := storageprobe.New(config.Relay.Service())
		if err != nil {
			return planeapi.Fail(conn, err)
		}
		relays := newRelayServer(service)
		defer relays.closeAll()
		plane.Relay = relays.handle
	}
	return planeapi.Serve(ctx, conn, plane)
}
