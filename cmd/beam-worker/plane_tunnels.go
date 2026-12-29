package main

import (
	"log"

	"github.com/Beam-Network/beam/internal/worker/node"
	tunnelsplane "github.com/Beam-Network/beam/internal/worker/planes/tunnels"
)

func init() { planeServers[tunnelsplane.PlaneName] = tunnelsplane.ServePlane }

func setupTunnelsPlane(host *planeHost, f *workerFlags, capabilities []string) string {
	config := tunnelsplane.ConfigFor(capabilities, f.allowPublicNetwork, host.processMode)
	if !config.Hosted() {
		return ""
	}
	if f.tunnelsPlane == "process" {
		workloads := node.NewWorkloads(tunnelsplane.PlaneName)
		for _, kind := range config.Kinds() {
			host.register(workloads.Handler(kind))
		}
		host.addPlane(node.PlaneSpec{Name: tunnelsplane.PlaneName, Capabilities: tunnelsplane.Capabilities(capabilities),
			Config: func() (any, error) { return config, nil }, Face: workloads})
		return "process"
	}
	handlers, err := tunnelsplane.Build(config)
	if err != nil {
		log.Fatal(err)
	}
	for _, handler := range handlers {
		host.register(handler)
	}
	return "integrated"
}
