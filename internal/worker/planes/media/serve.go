package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
)

const PlaneName = "media"

func ServePlane(ctx context.Context, conn *planeapi.Conn) error {

	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport.DialContext = shared.TransportDial(transport.DialContext)
	}
	var config Config
	if err := planeapi.ReceiveConfig(conn, PlaneName, &config); err != nil {
		return err
	}
	var err error
	if !config.Hosted() {
		err = errors.New("the Worker hosts no media (neither room.media.webrtc.v1 nor media roles)")
	} else {
		err = config.Check()
	}
	var stall time.Duration
	if err == nil {
		stall, err = capacityStall()
	}
	var plane *Plane
	if err == nil {
		plane, err = Build(config)
	}
	if err != nil {
		return planeapi.Fail(conn, err)
	}
	defer plane.Close()
	runContext, cancel := context.WithCancel(ctx)
	defer cancel()
	var binder wcp.MediaBinder
	if plane.Fleet != nil {
		go plane.Fleet.Run(runContext)
		binder = plane.Fleet
	}
	return planeapi.Serve(runContext, conn, planeapi.Plane{Handler: plane.Handler, Media: binder, CapacityStall: stall})
}

const CapacityStallEnvironment = "BEAM_MEDIA_PLANE_CAPACITY_STALL"

func capacityStall() (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(CapacityStallEnvironment))
	if value == "" {
		return 0, nil
	}
	stall, err := time.ParseDuration(value)
	if err != nil || stall == 0 {
		return 0, fmt.Errorf("media plane: %s=%q is not a non-zero duration", CapacityStallEnvironment, value)
	}
	return stall, nil
}
