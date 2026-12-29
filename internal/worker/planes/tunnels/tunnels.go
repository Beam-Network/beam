package tunnels

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/domain"
	tunnelhandler "github.com/Beam-Network/beam/internal/workload/handlers/tunnel"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const PlaneName = "tunnels"

type Config struct {
	HTTP bool `json:"http,omitempty"`
	TCP  bool `json:"tcp,omitempty"`

	AllowPublicListeners bool `json:"allow_public_listeners,omitempty"`

	Process bool `json:"process,omitempty"`
}

func ConfigFor(capabilities []string, allowPublicListeners, process bool) Config {
	return Config{HTTP: slices.Contains(capabilities, string(domain.KindTunnelHTTP)),
		TCP:                  slices.Contains(capabilities, string(domain.KindTunnelTCP)),
		AllowPublicListeners: allowPublicListeners, Process: process}
}

func (c Config) Hosted() bool { return c.HTTP || c.TCP }

func (c Config) Kinds() []domain.Kind {
	var kinds []domain.Kind
	if c.HTTP {
		kinds = append(kinds, domain.KindTunnelHTTP)
	}
	if c.TCP {
		kinds = append(kinds, domain.KindTunnelTCP)
	}
	return kinds
}

func Capabilities(capabilities []string) []string {
	var owned []string
	for _, capability := range capabilities {
		if strings.HasPrefix(capability, "tunnel.") {
			owned = append(owned, capability)
		}
	}
	return owned
}

func Build(config Config) ([]runtime.Handler, error) {
	handlerConfig := tunnelhandler.Config{AllowPublicListeners: config.AllowPublicListeners}
	var handlers []runtime.Handler
	for _, kind := range config.Kinds() {
		var handler runtime.Handler = tunnelhandler.NewHTTPHandler(handlerConfig)
		if kind == domain.KindTunnelTCP {
			handler = tunnelhandler.NewTCPHandler(handlerConfig)
		}
		if config.Process {
			isolated, err := subsystem.NewProcessHandler(handler, subsystem.Config{AllowPublicListeners: config.AllowPublicListeners})
			if err != nil {
				return nil, err
			}
			handler = isolated
		}
		handlers = append(handlers, handler)
	}
	return handlers, nil
}

func ServePlane(ctx context.Context, conn *planeapi.Conn) error {
	var config Config
	if err := planeapi.ReceiveConfig(conn, PlaneName, &config); err != nil {
		return err
	}
	if !config.Hosted() {
		return planeapi.Fail(conn, errors.New("the Worker runs no tunnel (neither tunnel.http nor tunnel.tcp)"))
	}
	handlers, err := Build(config)
	if err != nil {
		return planeapi.Fail(conn, err)
	}
	return planeapi.Serve(ctx, conn, planeapi.Plane{Handlers: handlers})
}
