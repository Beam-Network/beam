package compute

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
)

var gpuSettleWait = 90 * time.Second

func ServePlane(ctx context.Context, conn *planeapi.Conn) error {

	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport.DialContext = shared.TransportDial(transport.DialContext)
	}
	var config Config
	if err := planeapi.ReceiveConfig(conn, PlaneName, &config); err != nil {
		return err
	}
	var plane *Plane
	err := config.Check()
	if err == nil && config.Action.ControlAddress == "" {
		err = errors.New("the compute plane needs the node's control address: it reaches the circuit service there")
	}

	var circuits Circuits
	if err == nil && config.Circuits {
		var transport *subsystem.CircuitTransport
		if transport, err = subsystem.NewCircuitTransport(config.Action.ControlAddress, config.Action.ControlToken); err == nil {
			circuits = transport
		}
	}
	if err == nil {
		plane, err = Build(config, circuits)
	}
	if err != nil {
		return planeapi.Fail(conn, err)
	}
	defer plane.Close()
	log.Printf("compute plane ready: %v", Kinds(config))
	return planeapi.Serve(ctx, conn, planeapi.Plane{Handlers: plane.Handlers})
}
