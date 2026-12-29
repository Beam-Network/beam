package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	mediaplane "github.com/Beam-Network/beam/internal/orchestrator/planes/media"
	roomsplane "github.com/Beam-Network/beam/internal/orchestrator/planes/rooms"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/runs"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/transfers"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
)

type connectorRunner interface {
	Run(context.Context) error
}

type sessionsStatus struct {
	Sessions []session.SessionStatus       `json:"sessions"`
	Families []session.ControlFamilyStatus `json:"families,omitempty"`
}

type orchestratorPlanes struct {
	transfers *transfers.Plane
	rooms     *roomsplane.Plane
	media     *mediaplane.Plane
	runs      *runs.Plane
}

func controlPlanes(tasks *dispatch.Service, rooms *roomtransfer.Service, roomWorkloads *roomworkloads.Manager,
	relays transfers.StorageProbeRelayLink, run *runs.RunConnector) (orchestratorPlanes, error) {
	var planes orchestratorPlanes
	var err error
	if planes.transfers, err = transfers.New(tasks, relays); err != nil {
		return planes, err
	}
	planes.rooms = roomsplane.New(rooms, roomWorkloads)
	if roomWorkloads != nil {
		if planes.media, err = mediaplane.New(roomWorkloads); err != nil {
			return planes, err
		}
	}
	if run != nil {
		planes.runs = runs.NewPlane(run)
	}
	return planes, nil
}

func (planes orchestratorPlanes) list() []session.Plane {
	list := []session.Plane{planes.transfers, planes.rooms}
	if planes.media != nil {
		list = append(list, planes.media)
	}
	if planes.runs != nil {
		list = append(list, planes.runs)
	}
	return list
}

type connectors struct {
	control *session.BeamCoreConnector
	tunnel  *roomsplane.TunnelConnector
}

func newConnectors(tasks *dispatch.Service, rooms *roomtransfer.Service, roomWorkloads *roomworkloads.Manager,
	planes []session.Plane, beamCore, tunnel session.NATSConfig) (*connectors, error) {
	built := &connectors{}
	if beamCore.Enabled() {
		connector, err := session.NewBeamCoreConnector(beamCore)
		if err != nil {
			return nil, err
		}
		for _, plane := range planes {
			connector.AttachPlane(plane)
		}
		built.control = connector
	}
	if tunnel.Enabled() {
		connector, err := roomsplane.NewTunnelConnector(tunnel, tasks, rooms)
		if err != nil {
			return nil, err
		}
		connector.AttachRoomWorkloads(roomWorkloads)
		built.tunnel = connector
	}
	return built, nil
}

func (c *connectors) status() any {
	body := sessionsStatus{Sessions: []session.SessionStatus{}}
	if c.control != nil {
		body.Sessions = append(body.Sessions, c.control.Session())
		body.Families = c.control.Families()
	}
	if c.tunnel != nil {
		body.Sessions = append(body.Sessions, c.tunnel.Session())
	}
	return body
}

func (c *connectors) start(ctx context.Context, fail func(error)) {
	run := func(name string, current connectorRunner) {
		go func() {
			log.Printf("starting %s NATS connector", name)

			if err := current.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("%s NATS connector cannot start: %v", name, err)
				fail(fmt.Errorf("%s NATS connector cannot start: %w", name, err))
			}
		}()
	}
	if c.control != nil {
		run("beam-orchestrator-beamcore", c.control)
	}
	if c.tunnel != nil {
		run("beam-orchestrator-tunnel", c.tunnel)
	}
}

func replayDurable(ctx context.Context, tasks *dispatch.Service, rooms *roomtransfer.Service, roomWorkloads *roomworkloads.Manager) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tasks.ReplayResults(ctx)
			if rooms != nil {
				rooms.Replay(ctx)
			}
			if roomWorkloads != nil {
				roomWorkloads.Replay(ctx)
			}
		}
	}
}
