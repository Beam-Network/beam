package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	computeplane "github.com/Beam-Network/beam/internal/worker/planes/compute"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
)

var planeServers = map[string]func(context.Context, *planeapi.Conn) error{
	mediaplane.PlaneName:   mediaplane.ServePlane,
	computeplane.PlaneName: computeplane.ServePlane,
	roomsplane.PlaneName:   roomsplane.ServePlane,
}

const planeStartupRetries = 2

func servePlane(arguments []string) {
	var serveOne func(context.Context, *planeapi.Conn) error
	if len(arguments) == 1 {
		serveOne = planeServers[arguments[0]]
	}
	if serveOne == nil {
		names := make([]string, 0, len(planeServers))
		for name := range planeServers {
			names = append(names, name)
		}
		slices.Sort(names)
		log.Fatalf("usage: beam-worker plane <%s> (a plane is started by beam-worker serve)", strings.Join(names, "|"))
	}
	name := arguments[0]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	conn, err := planeapi.DialFromEnvironment(name, version)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	err = serveOne(ctx, conn)
	switch {
	case ctx.Err() != nil, err == nil:
	case errors.Is(err, planeapi.ErrPlaneGone):
		log.Printf("%s plane: the Worker node closed its connection; exiting", name)

		signalPlaneGroup()
	default:
		log.Printf("%s plane: %v", name, err)
		stop()
		_ = conn.Close()
		os.Exit(1)
	}
}

func (rt *workerRuntime) startPlanes(ctx context.Context) {
	if len(rt.host.planes) == 0 {
		return
	}
	rt.checkStartupPlanes()
	cgroups, limits := rt.planeCgroups()
	host, err := node.NewHost(node.HostConfig{Capabilities: rt.capabilities,
		SocketDir: filepath.Join(filepath.Dir(rt.flags.statePath), "planes"), StartupRetries: planeStartupRetries,
		Supervisor: planes.Config{DrainTimeout: rt.flags.planeOps.drainTimeout},
		Disabled:   rt.startup.processOff, Cgroups: cgroups, Limits: limits},
		rt.host.planes...)
	if err != nil {
		log.Fatal(err)
	}
	rt.host.onClose(func() error {
		host.Stop()
		return nil
	})
	if err := host.Start(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Fatal(err)
	}
	rt.planes = host.Planes()
	if rt.operator != nil {
		rt.operator.host.Store(host)
	}
}
