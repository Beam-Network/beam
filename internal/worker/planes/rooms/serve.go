package rooms

import (
	"context"
	"errors"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
)

func ServePlane(ctx context.Context, conn *planeapi.Conn) error {
	var config Config
	if err := planeapi.ReceiveConfig(conn, PlaneName, &config); err != nil {
		return err
	}
	if !config.Hosted() {
		return planeapi.Fail(conn, errors.New("the Worker hosts no room workload"))
	}
	plane, err := Build(config, Options{})
	if err != nil {
		return planeapi.Fail(conn, err)
	}
	defer plane.Close()
	return planeapi.Serve(ctx, conn, planeapi.Plane{Handlers: plane.Handlers})
}
