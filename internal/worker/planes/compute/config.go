package compute

import (
	"errors"

	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

const PlaneName = "compute"

type Config struct {
	Action subsystem.Config `json:"action"`

	Circuits bool `json:"circuits,omitempty"`

	NodeID string `json:"node_id"`

	Seats bool `json:"seats,omitempty"`

	Workspace bool `json:"workspace,omitempty"`
	Relay     bool `json:"relay,omitempty"`

	ListenAddress string `json:"listen_address,omitempty"`
	AdvertiseURL  string `json:"advertise_url,omitempty"`

	Relayed bool `json:"relayed,omitempty"`
}

func (c Config) Listener() bool { return c.ListenAddress != "" || c.AdvertiseURL != "" }

func (c Config) Check() error {
	serve := c.Action.ServeSeats
	switch {
	case !c.Seats:
		return errors.New("the compute plane hosts run seats (run.seat)")
	case c.NodeID == "":
		return errors.New("the compute plane needs the Worker's node id (its lane host's identity)")
	case c.Action.ActionScratch == "":
		return errors.New("the compute plane needs the action scratch root (--action-scratch)")
	case c.Listener() && c.Relayed:
		return errors.New("the compute plane has its own listener or a serve relay, not both")
	case c.Relay && !c.Listener():
		return errors.New("run.relay needs the compute plane's TLS listener (--run-addr)")
	case (serve || c.Workspace) && !c.Listener() && !c.Relayed:
		return errors.New("run.serve and run.workspace need the compute plane's TLS listener (--run-addr) or a serve relay")
	case c.Relayed && !serve && !c.Workspace:
		return errors.New("a serve relay carries serve seats or workspace legs")
	}
	if c.Listener() {
		if err := roomworkloads.ValidateDirectServerConfig(roomworkloads.DirectServerConfig{
			ListenAddress: c.ListenAddress, AdvertiseURL: c.AdvertiseURL}); err != nil {
			return errors.Join(errors.New("the compute plane's TLS listener (--run-addr, --run-advertise-url)"), err)
		}
	}
	return nil
}
