package main

import (
	"context"
	"log"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	transferplane "github.com/Beam-Network/beam/internal/worker/planes/transfer"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	distributionhandler "github.com/Beam-Network/beam/internal/workload/handlers/distribution"
)

func init() {
	planeServers[transferplane.PlaneName] = func(ctx context.Context, conn *planeapi.Conn) error {
		return transferplane.ServePlane(ctx, conn, transferHTTPClient())
	}
}

type transferPlane struct {
	config transferplane.Config

	process *node.TransferPlane
}

func setupTransferPlane(host *planeHost, f *workerFlags, capabilities []string, workerID string, circuits func() *circuit.Service) *transferPlane {
	config := transferplane.ConfigFor(capabilities)
	config.Process = host.processMode
	if config.Distribute {

		config.ControlAddress, config.ControlToken = host.processConfig.ControlAddress, host.processConfig.ControlToken
	}
	if contains(capabilities, contracts.StorageProbeRelayCapability) {
		config.Relay = &transferplane.RelayConfig{Environment: f.environment, WorkerID: workerID, PublicKeys: splitList(f.relayKeys)}
	}
	plane := &transferPlane{config: config}
	if f.transferPlane == "process" && config.Hosted() {
		plane.process = node.NewTransferPlane(transferplane.PlaneName)
		for _, kind := range config.Kinds() {
			host.register(plane.process.Handler(kind))
		}
		host.addPlane(node.PlaneSpec{Name: transferplane.PlaneName, Capabilities: transferplane.Capabilities(capabilities),
			Config: func() (any, error) { return plane.config, nil }, Face: plane.process, Hooks: plane.process.Hooks()})
		return plane
	}
	handlers, err := transferplane.Build(config, transferplane.Options{HTTPClient: transferHTTPClient(),
		Circuits:  func() distributionhandler.Transport { return circuits() },
		Subsystem: &host.processConfig})
	if err != nil {
		log.Fatal(err)
	}
	for _, handler := range handlers {
		host.register(handler)
	}
	return plane
}

func (p *transferPlane) mode() string {
	switch {
	case p.process != nil:
		return "process"
	case p.config.Hosted():
		return "integrated"
	}
	return ""
}
