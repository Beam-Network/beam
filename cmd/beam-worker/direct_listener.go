package main

import (
	"errors"
	"fmt"
	"log"
	"net"

	computerelay "github.com/Beam-Network/beam/internal/worker/planes/compute/relay"
	computeserve "github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	computeworkspace "github.com/Beam-Network/beam/internal/worker/planes/compute/workspace"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

const computeListenerFlags = "run-addr and run-advertise-url, or room-message-addr and room-message-advertise-url when compute shares the rooms listener"

type listenerFlags struct {
	addr, advertiseURL string

	own bool
}

func (l listenerFlags) configured() bool { return l.addr != "" && l.advertiseURL != "" }

func (l listenerFlags) none() bool { return l.addr == "" && l.advertiseURL == "" }

func (f *workerFlags) computeListener() listenerFlags {
	if f.runAddr != "" || f.runAdvertiseURL != "" {
		return listenerFlags{addr: f.runAddr, advertiseURL: f.runAdvertiseURL, own: true}
	}
	return listenerFlags{addr: f.roomMessageAddr, advertiseURL: f.roomMessageAdvertiseURL}
}

type directListeners struct {
	rooms *roomworkloadhandlers.DirectServer

	run *roomworkloadhandlers.DirectServer

	relayed *roomworkloadhandlers.DirectServer
}

func setupDirectListener(host *planeHost, f *workerFlags, capabilities []string, compute *computePlane,
	rooms *roomsPlane) ([]string, *roomworkloadhandlers.DirectServer) {
	capabilities, listeners, err := wireDirectListeners(host, f, capabilities, compute, rooms)
	if err != nil {
		log.Fatal(err)
	}
	return capabilities, listeners.rooms
}

func wireDirectListeners(host *planeHost, f *workerFlags, capabilities []string, compute *computePlane,
	rooms *roomsPlane) ([]string, directListeners, error) {
	roomsShare := rooms != nil && rooms.sharesListener
	var listeners directListeners
	if err := validateRoomDirectStartup(capabilities, f.roomMessageAddr, f.roomMessageAdvertiseURL); err != nil {
		return nil, listeners, err
	}
	if err := validateRunListenerStartup(capabilities, f.runAddr, f.runAdvertiseURL, f.roomMessageAddr); err != nil {
		return nil, listeners, err
	}
	run := f.computeListener()
	directRoomMessage := contains(capabilities, contracts.RoomMessageDirectCapability)
	directRoomStream := contains(capabilities, contracts.RoomStreamDirectCapability)
	runWorkspace := contains(capabilities, runseat.WorkspaceCapability)
	runServe := contains(capabilities, runseat.ServeCapability)

	if (runServe || runWorkspace) && !run.configured() && !run.none() {
		return nil, listeners, errors.New("run.serve and run.workspace need both room-message-addr and room-message-advertise-url (the Worker's TLS listener), or neither (a serve relay)")
	}
	relayed := (runServe || runWorkspace) && run.none()
	if relayed && f.wcpAddress == "" {
		return nil, listeners, fmt.Errorf("run.serve and run.workspace without a compute TLS listener (%s) need an orchestrator (a serve relay)", computeListenerFlags)
	}
	process := compute.config != nil
	if relayed && process {

		compute.config.Relayed, compute.config.Workspace = true, runWorkspace
		capabilities = append(capabilities, runseat.ServeRelayedCapability)
		runServe, runWorkspace = false, false
	} else if relayed {
		relayedServer := roomworkloadhandlers.NewDirectServer(roomworkloadhandlers.DirectServerConfig{Relayed: true})
		host.onClose(relayedServer.Close)
		if runServe {
			mounts, mountsErr := computeserve.NewServeMounts(f.actionScratch, relayedServer)
			if mountsErr != nil {
				return nil, listeners, mountsErr
			}
			compute.serveMounts = mounts
		}
		if runWorkspace {
			host.register(computeworkspace.NewWorkspaceHandler(f.actionScratch, relayedServer))
		}
		host.register(computerelay.NewServeBackHandler(relayedServer))
		capabilities = append(capabilities, runseat.ServeRelayedCapability)
		listeners.relayed = relayedServer
		runServe, runWorkspace = false, false
	}
	runRelay := contains(capabilities, runseat.RelayCapability)
	if runRelay && (!contains(capabilities, runseat.Capability) || !run.configured()) {
		return nil, listeners, fmt.Errorf("run.relay requires run.seat and a compute TLS listener (%s)", computeListenerFlags)
	}

	laneListener := (compute.seatLanes != nil || process) && run.configured()
	needRooms := directRoomMessage || directRoomStream
	needRun := runWorkspace || runServe || laneListener || runRelay
	if process && needRun {

		if !run.own {
			return nil, listeners, errors.New("the compute plane process needs its own TLS listener (--run-addr and --run-advertise-url): it never shares room-message-addr")
		}
		compute.config.ListenAddress, compute.config.AdvertiseURL = run.addr, run.advertiseURL
		compute.config.Workspace, compute.config.Relay = runWorkspace, runRelay
		if runRelay {
			capabilities = append(capabilities, runseat.ServeRelayCapability)
		}
		needRun = false
	}
	listen := func(addr, advertiseURL, flags string) (*roomworkloadhandlers.DirectServer, error) {
		server := roomworkloadhandlers.NewDirectServer(roomworkloadhandlers.DirectServerConfig{
			ListenAddress: addr, AdvertiseURL: advertiseURL})
		if err := server.Listen(); err != nil {
			return nil, fmt.Errorf("%s: %w", flags, err)
		}
		host.onClose(server.Close)
		return server, nil
	}
	if needRun && !run.own {

		if needRooms && !roomsShare {
			return nil, listeners, errRoomsPlaneShared
		}
		shared, err := listen(f.roomMessageAddr, f.roomMessageAdvertiseURL, "room-message-addr")
		if err != nil {
			return nil, listeners, err
		}
		listeners.run = shared
		if needRooms {
			listeners.rooms = shared
		}
	}
	if needRun && run.own {

		own, err := listen(run.addr, run.advertiseURL, "run-addr")
		if err != nil {
			return nil, listeners, err
		}
		listeners.run = own
	}
	if server := listeners.run; server != nil {
		if laneListener {
			compute.seatLanes.AttachServer(server)
		}
		if runServe {

			mounts, mountsErr := computeserve.NewServeMounts(f.actionScratch, server)
			if mountsErr != nil {
				return nil, listeners, mountsErr
			}
			compute.serveMounts = mounts
		}
		if runRelay {

			host.register(computerelay.NewRelayHandler(server))
			capabilities = append(capabilities, runseat.ServeRelayCapability)
		}
		if runWorkspace {

			host.register(computeworkspace.NewWorkspaceHandler(f.actionScratch, server))
		}
	}
	if process {

		if err := compute.registerProcess(host, capabilities); err != nil {
			return nil, listeners, err
		}
	}
	return capabilities, listeners, nil
}

func validateRunListenerStartup(capabilities []string, runAddr, runAdvertiseURL, roomMessageAddr string) error {
	if runAddr == "" && runAdvertiseURL == "" {
		return nil
	}
	if runAddr == "" || runAdvertiseURL == "" {
		return errors.New("run-addr and run-advertise-url go together: they configure the compute plane's TLS listener")
	}
	if err := roomworkloadhandlers.ValidateDirectServerConfig(roomworkloadhandlers.DirectServerConfig{
		ListenAddress: runAddr, AdvertiseURL: runAdvertiseURL}); err != nil {
		return fmt.Errorf("run-addr and run-advertise-url (the compute plane's TLS listener): %w", err)
	}
	if !contains(capabilities, runseat.Capability) {
		return errors.New("run-addr and run-advertise-url configure the compute plane's TLS listener: they need run.seat")
	}
	if sameListenPort(runAddr, roomMessageAddr) {
		return errors.New("run-addr must use another port than room-message-addr: rooms and compute each have their own listener")
	}
	return nil
}

func sameListenPort(first, second string) bool {
	firstHost, firstPort, firstErr := net.SplitHostPort(first)
	secondHost, secondPort, secondErr := net.SplitHostPort(second)
	if firstErr != nil || secondErr != nil || firstPort != secondPort || firstPort == "0" {
		return false
	}
	wildcard := func(host string) bool { return host == "" || host == "0.0.0.0" || host == "::" }
	return firstHost == secondHost || wildcard(firstHost) || wildcard(secondHost)
}
