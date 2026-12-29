package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/node"
	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

const (
	roomsPlaneProcess    = "process"
	roomsPlaneIntegrated = "integrated"
)

type roomsPlane struct {
	config roomsplane.Config

	mode string

	built *roomsplane.Plane

	workloads *node.Workloads

	sharesListener bool
}

var errRoomsPlaneShared = errors.New("--rooms-plane process needs the rooms direct listener (--room-message-addr) " +
	"for rooms alone, but compute (run.seat) shares it because --run-addr is unset: set --run-addr and " +
	"--run-advertise-url to give compute its own listener, or run rooms in the Worker process (--rooms-plane integrated)")

func resolveRoomsPlane(f *workerFlags, capabilities []string) (*roomsPlane, string, error) {
	if err := roomsplane.CheckCapabilities(capabilities); err != nil {
		return nil, "", err
	}
	config := roomsplane.ConfigFromCapabilities(capabilities)
	config.MessageAddress, config.MessageAdvertiseURL = f.roomMessageAddr, f.roomMessageAdvertiseURL
	config.TransferAddress, config.TransferAdvertiseURL = f.roomTransferAddr, f.roomTransferAdvertiseURL
	config.StorageAddress, config.StorageAdvertiseURL = f.roomStorageAddr, f.roomStorageAdvertiseURL
	config.NetAddress, config.NetAdvertiseAddress = f.roomNetAddr, f.roomNetAdvertiseAddr
	config.Isolate = f.subsystemMode == "process"
	if err := config.Check(); err != nil {
		return nil, "", err
	}
	plane := &roomsPlane{config: config}
	if !config.Hosted() {
		if f.roomsPlane != "" && f.roomsPlane != roomsPlaneProcess && f.roomsPlane != roomsPlaneIntegrated {
			return nil, "", errRoomsPlaneMode
		}
		return plane, "", nil
	}

	shared := config.Direct() && computeSharesRoomsListener(f, capabilities)
	switch f.roomsPlane {
	case roomsPlaneProcess:
		if shared {
			return nil, "", errRoomsPlaneShared
		}
		plane.mode = roomsPlaneProcess
	case roomsPlaneIntegrated:
		plane.mode, plane.sharesListener = roomsPlaneIntegrated, shared
	case "":
		if !shared {
			plane.mode = roomsPlaneProcess
			break
		}
		plane.mode, plane.sharesListener = roomsPlaneIntegrated, true
		return plane, "rooms plane integrated: compute (run.seat) shares the rooms direct listener " +
			"(--room-message-addr) because --run-addr is unset, and a rooms plane process would take compute's " +
			"endpoints down with it; set --run-addr and --run-advertise-url to run rooms as a plane process", nil
	default:
		return nil, "", errRoomsPlaneMode
	}
	return plane, "", nil
}

var errRoomsPlaneMode = fmt.Errorf("--rooms-plane must be %s or %s", roomsPlaneProcess, roomsPlaneIntegrated)

func computeSharesRoomsListener(f *workerFlags, capabilities []string) bool {
	run := f.computeListener()
	return contains(capabilities, runseat.Capability) && !run.own && run.configured()
}

func prepareRoomsPlane(f *workerFlags, capabilities []string) *roomsPlane {
	plane, fallback, err := resolveRoomsPlane(f, capabilities)
	if err != nil {
		log.Fatal(err)
	}
	if fallback != "" {
		log.Print(fallback)
	}
	return plane
}

func setupRoomsPlane(host *planeHost, plane *roomsPlane, capabilities []string, shared *roomworkloadhandlers.DirectServer) {
	switch plane.mode {
	case roomsPlaneProcess:
		plane.workloads = node.NewWorkloads(roomsplane.PlaneName)
		for _, kind := range plane.config.Kinds() {
			host.register(plane.workloads.Handler(kind))
		}
		host.addPlane(plane.spec(capabilities))
	case roomsPlaneIntegrated:
		built, err := roomsplane.Build(plane.config, roomsplane.Options{SharedDirect: shared})
		if err != nil {
			log.Fatal(err)
		}
		host.onClose(built.Close)
		for _, handler := range built.Handlers {
			host.register(handler)
		}
		plane.built = built
	}
}

func (p *roomsPlane) spec(capabilities []string) node.PlaneSpec {
	spec := node.PlaneSpec{Name: roomsplane.PlaneName, Capabilities: roomsplane.Capabilities(capabilities),
		Config: func() (any, error) { return p.config, nil }, Face: p.workloads}
	if p.config.Direct() {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "room-message", Network: "tcp", Address: p.config.MessageAddress})
	}
	if p.config.Transfers() {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "room-transfer", Network: "tcp", Address: p.config.TransferAddress})
	}
	if p.config.Storage {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "room-storage", Network: "tcp", Address: p.config.StorageAddress})
	}
	if p.config.DirectNet {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "room-net", Network: "udp", Address: p.config.NetAddress})
	}
	return spec
}
