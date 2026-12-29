package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/registryauth"
	"github.com/Beam-Network/beam/internal/worker/node"
	computeplane "github.com/Beam-Network/beam/internal/worker/planes/compute"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	computelanes "github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	computeserve "github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (p *computePlane) registerProcess(host *planeHost, capabilities []string) error {
	config := *p.config
	if err := config.Check(); err != nil {
		return fmt.Errorf("compute plane: %w", err)
	}
	p.process = node.NewWorkloads(computeplane.PlaneName)
	for _, kind := range computeplane.Kinds(config) {
		host.register(p.process.Handler(kind))
	}

	host.register(computeseat.NewSignalHandler(config.Action.ActionScratch))
	spec := node.PlaneSpec{Name: computeplane.PlaneName, Capabilities: computePlaneCapabilities(capabilities),
		Config: func() (any, error) { return config, nil }, Face: p.process,
		EnvironmentPrefixes: computeEnvironmentPrefixes}
	if config.Listener() {
		spec.Listeners = []planes.Listener{{Name: "run", Network: "tcp", Address: config.ListenAddress}}
	}
	if inline := host.processConfig.RegistryAuthInline; inline != "" {

		spec.Environment = []string{registryauth.Environment + "=" + inline}
	}
	host.addPlane(spec)
	return nil
}

var computeEnvironmentPrefixes = []string{"BEAM_SERVE_", "BEAM_PREDICT_", "BEAM_SANDBOX_", "HF_ENDPOINT"}

func computePlaneCapabilities(capabilities []string) []string {
	var compute []string
	for _, capability := range capabilities {
		if strings.HasPrefix(capability, "run.") || strings.HasPrefix(capability, "serve.") {
			compute = append(compute, capability)
		}
	}
	return compute
}

func (p *computePlane) mode() string {
	switch {
	case p.config != nil:
		return computePlaneProcess
	case p.seatLanes != nil:
		return computePlaneIntegrated
	}
	return ""
}

type computePlane struct {
	seatLanes *computelanes.SeatLanes

	serveMounts *computeserve.ServeMounts

	config *computeplane.Config

	process *node.Workloads
}

const (
	computePlaneProcess    = "process"
	computePlaneIntegrated = "integrated"
)

func computePlaneMode(f *workerFlags, capabilities []string) (string, error) {
	if !contains(capabilities, runseat.Capability) {
		return "", nil
	}
	switch f.computePlane {
	case computePlaneIntegrated:
		return computePlaneIntegrated, nil
	case "", computePlaneProcess:
	default:
		return "", fmt.Errorf("--compute-plane must be %s or %s", computePlaneProcess, computePlaneIntegrated)
	}
	if run := f.computeListener(); !run.own && run.configured() {
		if f.computePlane == computePlaneProcess {
			return "", errors.New("--compute-plane process: the compute plane process owns its TLS listener and never shares the rooms listener; " +
				"set --run-addr and --run-advertise-url (or neither listener pair, for a serve relay), or run --compute-plane integrated")
		}
		log.Printf("compute plane: integrated in the Worker process, sharing the rooms listener (--room-message-addr); " +
			"set --run-addr and --run-advertise-url to run it in its own process")
		return computePlaneIntegrated, nil
	}
	return computePlaneProcess, nil
}

func setupComputePlane(host *planeHost, f *workerFlags, capabilities []string, nodeID string, actionMaxPids int64,
	registryAuth *registryauth.Store, circuits func() *circuit.Service) *computePlane {
	plane := &computePlane{}
	if contains(capabilities, "action.execute") {
		log.Fatal("action.execute was removed; enable run.seat for OCI/WASI distributed runs")
	}
	if contains(capabilities, runseat.ServeCapability) && !contains(capabilities, runseat.Capability) {
		log.Fatal("run.serve comes with run.seat")
	}
	if contains(capabilities, runseat.StreamsCapability) && !contains(capabilities, runseat.Capability) {
		log.Fatal("run.streams comes with run.seat")
	}
	mode, err := computePlaneMode(f, capabilities)
	if err != nil {
		log.Fatal(err)
	}
	actionConfig := computehost.Config{
		CacheRoot: f.actionCache, ScratchRoot: f.actionScratch,
		AllowedPermissions: splitList(f.actionPermissions), RegistryHosts: splitList(f.actionRegistryHosts),
		ControlHosts: splitList(f.actionControlHosts), OCIBinary: f.actionOCIBinary, WasmtimeBinary: f.actionWasmtime,
		RequirePublisherSignature: f.actionPublisherSignature, TrustedPublisherKeys: splitList(f.actionPublisherKeys),
		GPUCount: f.gpuCount, GPULockDirectory: f.gpuLockDir, MaxPids: actionMaxPids, MaximumTimeout: f.actionMaxTimeout,
		ActionRuntimeUnsigned: f.actionRuntimeUnsigned, RegistryAuth: registryAuth,
		ModelCacheBytes: f.serveModelCacheBytes, ModelPrefetch: f.servePrefetch,
		ModelPrefetchBytesPerSecond: f.servePrefetchMbps * 1_000_000 / 8,
	}
	if _, err := modelcache.ParseHints(f.servePrefetch); err != nil {
		log.Fatalf("--serve-prefetch: %v", err)
	}
	if f.serveModelCacheBytes < 0 || f.servePrefetchMbps < 0 {
		log.Fatal("--serve-model-cache-bytes and --serve-prefetch-mbps are 0 or more")
	}
	if strings.TrimSpace(f.servePrefetch) != "" && f.serveModelCacheBytes == 0 {

		log.Fatal("--serve-prefetch needs a weight cache budget (--serve-model-cache-bytes)")
	}
	if mode == computePlaneProcess {

		action := host.processConfig.ForKind(domain.KindRunSeat)
		action.ServeSeats = contains(capabilities, runseat.ServeCapability)

		plane.config = &computeplane.Config{Action: action, NodeID: nodeID, Seats: true,
			Circuits: f.circuitAddress != "" || f.wcpAddress != ""}
		return plane
	}
	if f.gpuCount > 0 && contains(capabilities, runseat.Capability) {

		actionConfig.GPUGate = computehost.StartGPUGate(context.Background(), f.actionOCIBinary, f.gpuLockDir, f.gpuCount, log.Printf)
	}

	if contains(capabilities, runseat.Capability) {
		lanes, lanesErr := computelanes.NewSeatLanes(f.actionScratch, nodeID, func() computelanes.LaneCircuits {
			circuitService := circuits()
			if circuitService == nil {
				return nil
			}
			return circuitService
		}, computelanes.NewSeatDirectories(actionConfig.HTTPClient, actionConfig.RegistryHosts))
		if lanesErr != nil {
			log.Fatal(lanesErr)
		}
		plane.seatLanes = lanes
	}
	if contains(capabilities, runseat.Capability) {

		seatConfig := computeseat.SeatConfig{Config: actionConfig,
			Transport: func() computeseat.ExchangeTransport {
				circuitService := circuits()
				if circuitService == nil {
					return nil
				}
				return circuitService
			},
			Lanes: func() computelanes.LaneHost { return plane.seatLanes }}
		if contains(capabilities, runseat.ServeCapability) {
			seatConfig.ServeMounts = func() computeserve.ServeMounter {
				if plane.serveMounts == nil {
					return nil
				}
				return plane.serveMounts
			}
		}
		seatHandler, err := computeseat.NewSeatHandler(seatConfig)
		if err != nil {
			log.Fatal(err)
		}

		computeseat.StartModelCache(context.Background(), actionConfig)

		host.isolate(seatHandler)
		host.isolate(computeseat.NewSignalHandler(f.actionScratch))
	}
	return plane
}
