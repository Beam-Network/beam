package main

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	roomsplane "github.com/Beam-Network/beam/internal/orchestrator/planes/rooms"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/runs"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
)

func planeUnits(configured orchestratorPlanes, tasks *dispatch.Service, roomWorkloads *roomworkloads.Manager,
	tunnel *roomsplane.TunnelConnector, action *runs.ActionConnector, runsFail func(error) bool) []supervision.Unit {
	rooms := supervision.Unit{Name: "rooms", Planes: []session.Plane{configured.rooms},
		Idle: idleSources(tasks, dispatch.SourceRoomTransfer, dispatch.SourceRoomDatagram, dispatch.SourceRoomMessage,
			dispatch.SourceRoomCommand, dispatch.SourceRoomStream, dispatch.SourceRoomNet, dispatch.SourceTunnel)}
	if tunnel != nil {

		rooms.Available = tunnel.SetRoomsAvailable
	}
	units := []supervision.Unit{
		{Name: "transfers", Planes: []session.Plane{configured.transfers},
			Idle: idleSources(tasks, dispatch.SourceBeamCore)},
		rooms,
	}
	if configured.media != nil {

		units = append(units, supervision.Unit{Name: "media", Planes: []session.Plane{configured.media},
			Start:     roomWorkloads.StartMedia,
			Available: func(available bool) { roomWorkloads.WithholdMedia(!available) },
			Idle:      func() bool { return len(roomWorkloads.MediaNodes()) == 0 }})
	}
	if configured.runs != nil {

		unit := supervision.Unit{Name: "runs", Planes: []session.Plane{configured.runs},
			Idle: idleSources(tasks, dispatch.SourceRun), KeepAttached: []session.ControlFamily{session.FamilyRunExchange}}
		if action != nil {
			unit.Available, unit.Features = action.SetRunsAvailable, action.RunFeatures
			if run := action.RunConnector(); run != nil {

				unit.Start, unit.Warnings = run.Supervised(runsFail), run.Warnings
			}
		}
		units = append(units, unit)
	}
	return units
}

func supervisePlanes(ctx context.Context, built *connectors, configured orchestratorPlanes,
	tasks *dispatch.Service, roomWorkloads *roomworkloads.Manager, action *runs.ActionConnector) (*supervision.Planes, error) {

	var supervisor atomic.Pointer[supervision.Planes]
	runsFail := func(err error) bool {
		if supervised := supervisor.Load(); supervised != nil {
			return supervised.Fail("runs", err)
		}
		return false
	}
	supervised, err := supervision.New(supervision.Config{Families: built.control},
		planeUnits(configured, tasks, roomWorkloads, built.tunnel, action, runsFail)...)
	if err != nil {
		return nil, err
	}
	supervisor.Store(supervised)
	built.control.OnPlanePanic(supervised.PlanePanic)
	if built.tunnel != nil {
		built.tunnel.OnPanic(func(err error) { supervised.Fail("rooms", err) })
	}
	if configured.media != nil {

		roomWorkloads.OnMediaPanic(func(panicked *roomworkloads.MediaPanic) { supervised.Fail("media", panicked) })
	}
	if err := supervised.Start(ctx); err != nil {
		return nil, err
	}
	return supervised, nil
}

func idleSources(tasks *dispatch.Service, sources ...dispatch.Source) func() bool {
	return func() bool {
		for _, record := range tasks.Records() {
			if slices.Contains(sources, record.Source) && !finished(record.State) {
				return false
			}
		}
		return true
	}
}

func finished(state dispatch.State) bool {
	switch state {
	case dispatch.StateCompleted, dispatch.StateFailed, dispatch.StateCancelled, dispatch.StateRejected:
		return true
	}
	return false
}
