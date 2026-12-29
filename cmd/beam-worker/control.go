package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/evidence"
	"github.com/Beam-Network/beam/internal/resources/measure"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func (rt *workerRuntime) run() {
	f := rt.flags
	rt.openEngine()
	rt.workerServer.AttachPlanes(rt.newPlaneOperator())
	httpServer := &http.Server{Handler: rt.workerServer.Handler(), ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rt.startUsageSampler(ctx)
	rt.startStorageProbeRelay()
	rt.openReceipts()
	rt.startCircuits(ctx)
	httpErrors := make(chan error, 1)
	go func() { httpErrors <- httpServer.Serve(rt.controlListener) }()
	rt.startPlanes(ctx)
	if err := rt.engine.Recover(ctx); err != nil {
		log.Fatal(err)
	}
	go rt.engine.Reconcile(ctx, time.Second)
	if rt.media.fleet != nil {
		go rt.media.fleet.Run(ctx)
	}
	if rt.receipts != nil {
		go func() {
			if err := rt.receipts.Run(ctx, rt.engine.Results()); err != nil && ctx.Err() == nil {
				log.Printf("receipt recorder stopped: %v", err)
				stop()
			}
		}()
	}
	rt.startWCP(ctx, stop)
	go func() {
		<-ctx.Done()
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownContext)
	}()
	planeModes := ""
	for _, plane := range []struct{ name, mode string }{{"transfer", rt.transfer.mode()}, {"tunnels", rt.tunnelsMode},
		{"media", rt.media.mode()}, {"compute", rt.compute.mode()}} {
		if plane.mode != "" {
			planeModes += " " + plane.name + "_plane=" + plane.mode
		}
	}
	if rt.rooms != nil && rt.rooms.mode != "" {
		planeModes += " rooms_plane=" + rt.rooms.mode
	}
	log.Printf("Beam Worker %s worker_id=%s listening on %s capabilities=%s subsystem_mode=%s%s", version, rt.identity.WorkerID, rt.controlAddress, strings.Join(rt.capabilities, ","), f.subsystemMode, planeModes)
	select {
	case <-ctx.Done():
	case err := <-httpErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}
}

func (rt *workerRuntime) openEngine() {
	store, err := runtime.OpenFileStore(rt.flags.statePath)
	if err != nil {
		log.Fatal(err)
	}
	engine, err := runtime.NewEngine(rt.identity.WorkerID, rt.capabilities, rt.host.registry, rt.governor, store)
	if err != nil {
		log.Fatal(err)
	}
	workerServer, err := server.New(rt.identity, rt.capabilities, engine, rt.governor, store, rt.controlToken)
	if err != nil {
		log.Fatal(err)
	}
	if rt.compute.seatLanes != nil {
		workerServer.AttachLanes(rt.compute.seatLanes)
	}
	if rt.compute.serveMounts != nil {
		workerServer.AttachServeMounts(rt.compute.serveMounts)
	}
	rt.store, rt.engine, rt.workerServer = store, engine, workerServer
}

func (rt *workerRuntime) startUsageSampler(ctx context.Context) {
	if rt.declaredCapacity == nil {
		return
	}
	rt.usageSampler = measure.NewSampler(measure.SamplerConfig{
		Engine: measure.ResolveEngine(rt.flags.actionOCIBinary), ScratchRoot: rt.flags.actionScratch,
		GPUs: rt.capacity.GPUCount > 0, Workloads: measuredWorkloads(rt.store),
	})
	go rt.usageSampler.Run(ctx)
}

func (rt *workerRuntime) startStorageProbeRelay() {
	f := rt.flags
	if !contains(rt.capabilities, contracts.StorageProbeRelayCapability) {
		return
	}

	relayService, relayErr := storageprobe.New(storageprobe.Config{Environment: f.environment, WorkerID: rt.identity.WorkerID,
		PublicKeys: splitList(f.relayKeys)})
	if relayErr != nil {
		log.Fatal(relayErr)
	}
	if rt.transfer.process != nil {

		rt.relayBinder = rt.transfer.process.Bind
	} else {
		rt.relayBinder = func(orchestratorHotkey string, emitter wcp.StorageProbeRelayEmitter) wcp.StorageProbeRelaySession {
			return relayService.Bind(orchestratorHotkey, emitter)
		}
	}
	log.Printf("storage probe relay enabled environment=%s key_ids=%s", f.environment, strings.Join(relayService.KeyIDs(), ","))
}

func (rt *workerRuntime) openReceipts() {
	if rt.flags.wcpAddress == "" {
		return
	}
	receiptJournal, err := evidence.OpenFileJournal(rt.flags.receiptState)
	if err != nil {
		log.Fatal(err)
	}
	rt.receipts, err = evidence.NewRecorder(rt.identity, rt.nodePrivateKey, receiptJournal, rt.store)
	if err != nil {
		log.Fatal(err)
	}
}

func (rt *workerRuntime) startCircuits(ctx context.Context) {
	f := rt.flags
	if f.circuitAddress != "" {
		table, err := circuit.OpenTable(f.circuitState, rt.identity)
		if err != nil {
			log.Fatal(err)
		}
		rt.circuitService, err = circuit.NewService(rt.identity, rt.nodePrivateKey, table)
		if err != nil {
			log.Fatal(err)
		}
		boundEndpoint, err := rt.circuitService.Listen(ctx, f.circuitAddress)
		if err != nil {
			log.Fatal(err)
		}
		rt.circuitEndpoint = f.circuitAdvertise
		if rt.circuitEndpoint == "" {
			rt.circuitEndpoint = boundEndpoint
		}
		if err := validateAdvertisedEndpoint(rt.circuitEndpoint); err != nil {
			log.Fatal(err)
		}
		rt.workerServer.AttachCircuits(rt.circuitService)
		log.Printf("Beam Circuit listening on %s advertised as %s", boundEndpoint, rt.circuitEndpoint)
	} else if contains(rt.capabilities, runseat.Capability) && f.wcpAddress != "" {

		table, err := circuit.OpenTable(f.circuitState, rt.identity)
		if err != nil {
			log.Fatal(err)
		}
		rt.circuitService, err = circuit.NewService(rt.identity, rt.nodePrivateKey, table)
		if err != nil {
			log.Fatal(err)
		}
		rt.circuitService.Start(ctx)
		rt.workerServer.AttachCircuits(rt.circuitService)
		log.Printf("Beam Circuit dial_only: no circuit listener, this Worker dials the run circuits' Workers that have an endpoint")
	}
}

func (rt *workerRuntime) startWCP(ctx context.Context, stop context.CancelFunc) {
	f := rt.flags
	if f.wcpAddress == "" {
		return
	}
	if f.wcpCA == "" || f.wcpServerName == "" {
		log.Fatal("WCP CA and TLS server name are required when WCP is enabled")
	}
	caBytes, err := os.ReadFile(f.wcpCA)
	if err != nil {
		log.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caBytes) {
		log.Fatal("WCP CA does not contain a certificate")
	}
	delegationBytes, err := base64.RawURLEncoding.DecodeString(f.delegation)
	if err != nil {
		log.Fatal("invalid Orchestrator delegation")
	}
	config := wcp.ClientConfig{
		Address: f.wcpAddress, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: f.wcpServerName},
		PrivateKey: rt.nodePrivateKey, Identity: rt.identity, OrchestratorDelegation: delegationBytes,
		SoftwareVersion: version, Region: f.region, Capabilities: rt.capabilities,
		TotalResources: rt.governor.Snapshot().Capacity, Engine: rt.engine, Governor: rt.governor, Store: rt.store,
		CircuitEndpoint: rt.circuitEndpoint, Circuits: rt.circuitService,
		Receipts: rt.receipts, StorageProbeRelays: rt.relayBinder,
		Declared: rt.declaredCapacity, Usage: rt.usageSampler.Usage,
		Media: rt.media.binder(),
	}
	if rt.planes != nil {

		config.CapabilitiesFunc, config.CapabilitiesChanged = rt.planes.Capabilities, rt.planes.Changed()
	}
	wcpClient, err := wcp.NewClient(config)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		if err := wcpClient.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("WCP client stopped: %v", err)
			stop()
		}
	}()
}
