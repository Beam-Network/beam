package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/localauth"
	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	roomsplane "github.com/Beam-Network/beam/internal/orchestrator/planes/rooms"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/runs"
	"github.com/Beam-Network/beam/internal/orchestrator/reachability"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	orchestratorserver "github.com/Beam-Network/beam/internal/orchestrator/server"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	versioninfo "github.com/Beam-Network/beam/internal/version"
)

var version = versioninfo.Version

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println(version)
	case "serve":
		serve(os.Args[2:])
	case "plane":
		os.Exit(planeCommand(os.Args[2:], os.Stdout, os.Stderr))
	case "human-verify":
		os.Exit(humanVerifyCommand(os.Args[2:], os.Stdout, os.Stderr))
	default:
		usage()
		os.Exit(2)
	}
}

func serve(arguments []string) {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	orchestratorID := flags.String("orchestrator-id", os.Getenv("BEAM_ORCHESTRATOR_ID"), "optional Orchestrator id override; generated and persisted when empty")
	hotkey := flags.String("hotkey", os.Getenv("BEAM_BITTENSOR_HOTKEY"), "optional Bittensor hotkey association")
	netuid := flags.Uint("netuid", 0, "Bittensor subnet netuid")
	addr := flags.String("addr", "127.0.0.1:8781", "owner-local Orchestrator API listen address")
	controlTokenFlag := flags.String("control-token", os.Getenv("BEAM_ORCHESTRATOR_CONTROL_TOKEN"), "bearer token for the Orchestrator API; generated next to the registry state when empty")
	statePath := flags.String("state", "data/orchestrator/registry.json", "durable Orchestrator registry path")
	wcpAddr := flags.String("wcp-addr", os.Getenv("BEAM_WCP_LISTEN_ADDR"), "TLS WCP listen address; empty disables WCP")
	wcpCert := flags.String("wcp-tls-cert", os.Getenv("BEAM_WCP_TLS_CERT"), "WCP TLS certificate")
	wcpKey := flags.String("wcp-tls-key", os.Getenv("BEAM_WCP_TLS_KEY"), "WCP TLS private key")
	wcpJournal := flags.String("wcp-journal", "data/orchestrator/wcp-events.jsonl", "durable WCP circuit journal")
	taskState := flags.String("task-state", "data/orchestrator/tasks.json", "durable external task orchestration state")
	roomTransferState := flags.String("room-transfer-state", "data/orchestrator/room-transfers.json", "durable room transfer orchestration state")
	roomWorkloadState := flags.String("room-workload-state", "data/orchestrator/room-workloads", "durable generic room workload state directory")
	ensureStreams := flags.Bool("nats-ensure-streams", false, "create missing JetStream task streams (development only)")
	beamCoreNATS := natsFlags(flags, "beamcore", "BEAMCORE", "", "", "", "")
	flags.StringVar(&beamCoreNATS.Environment, "beamcore-environment", envOrDefault("BEAM_ENV", "dev"), "BeamCore control environment")
	flags.StringVar(&beamCoreNATS.ControlPrefix, "beamcore-control-prefix", envOrDefault("BEAMCORE_CONTROL_PREFIX", session.DefaultControlPrefix), "BeamCore orchestrator control subject prefix")
	flags.StringVar(&beamCoreNATS.GatewayURL, "beamcore-gateway-url", os.Getenv("BEAMCORE_GATEWAY_URL"), "public orchestrator URL registered with BeamCore")
	flags.StringVar(&beamCoreNATS.PublicAPIURL, "beamcore-public-api-url", os.Getenv("BEAM_PUBLIC_API_URL"), "BeamCore Public API URL used to classify duplicate control-session denials")
	beamCoreNATS.SoftwareVersion = version
	roomTunnelCoordinatorURL := flags.String("room-tunnel-coordinator-url", os.Getenv("BEAM_ROOM_TUNNEL_COORDINATOR_URL"), "room tunnel coordinator HTTPS URL")
	tunnelNATS := natsFlags(flags, "tunnel", "BEAM_TUNNEL", "TUNNEL_WORKLOADS", "beam.workloads.tunnel.tasks",
		"beam.workloads.tunnel.results", "beam-orchestrator-tunnel")
	flags.StringVar(&tunnelNATS.ProvisionSubject, "tunnel-nats-provision-subject", "beam.workloads.tunnel.provision", "Tunnel coordinator room lease request/reply subject")
	actionRuntime := flags.Bool("action-runtime", os.Getenv("BEAM_ACTION_RUNTIME") == "true", "open the action runtime session (beam.orch.action.v1) with the BeamCore credentials; off by default")
	actionTrustLevels := flags.String("action-trust-levels", envOrDefault("BEAM_ACTION_TRUST_LEVELS", "builtin,verified"), "action trust levels accepted (builtin, verified, external)")
	actionRuntimes := flags.String("action-runtimes", envOrDefault("BEAM_ACTION_RUNTIMES", "oci,wasi"), "action sandbox runtimes offered (oci, wasi)")
	actionImagePull := flags.String("action-image-pull", envOrDefault("BEAM_ACTION_IMAGE_PULL", defaultActionImagePull), "registry hosts (docker.io, ghcr.io, …; * any) whose pinned OCI action images Workers pull by digest when missing (private ones with their operator's --action-registry-auth-file); "+actionImagePullNone+": Workers run only pre-pulled images")
	actionMaxConcurrent := flags.Int64("action-max-concurrent", 0, "actions run at once; 0 is one per Worker that runs actions")
	runSeats := runSeatsFlag(flags)
	runServe := flags.Bool("run-serve", os.Getenv("BEAM_RUN_SERVE") == "true", "host serve seats (Playground sessions, run.serve) on the Workers listing run.serve; needs --run-seats; off by default")
	serveHubOrigins := flags.String("serve-hub-origins", os.Getenv("BEAM_SERVE_HUB_ORIGINS"), "Beam Hub origins (https://hub.example.com, comma-separated) whose models serve seats and the bound models of run seats may fetch (source beam-hub); empty: no Beam Hub model")
	site := flags.String("site", os.Getenv("BEAM_ORCHESTRATOR_SITE"), "the site of this orchestrator's Workers, a run seat's site locality label (1..64 of [A-Za-z0-9._:-]); empty: none")
	capacityCeiling := flags.String("capacity-ceiling", os.Getenv("BEAM_CAPACITY_CEILING"), "the share of each Worker's declared capacity budgeted for shareable seats (serve and lane seats), per resource: memory=0.8,vram=0.8,scratch=0.9,cpu=0.8 (memory, vram, scratch 0.5..1; cpu 0.5..2); an entry left out keeps its default")
	workerReachability := flags.Bool("worker-reachability", os.Getenv("BEAM_WORKER_REACHABILITY") != "false", "verify each Worker's reachability class by dialling its advertised circuit endpoint back and report it to AR once AR accepts it; false: report no class")
	reachabilityPeriod := flags.Duration("worker-reachability-period", reachability.DefaultPeriod, "how often a direct Worker's circuit endpoint is probed again; a Worker whose endpoint stops answering is relay_only within one period")
	serveHeads := flags.Bool("serve-heads", os.Getenv("BEAM_SERVE_HEADS") != "false", "run split serves' heads on Workers (run.serve.head, IA W3-HW2) when --run-serve is on; false: never advertise run.serve.head and refuse head offers")
	capacityTuning := flags.String("capacity-tuning", os.Getenv("BEAM_CAPACITY_TUNING"), "the numbers of right-sizing, Worker health and reclaim of shared Workers (W3), key=value entries, each optional: warmup_minutes=10, warmup_calls=50, memory_request=1.15, vram_request=1.1, memory_limit=1.5, cpu_burst=2, health_incident=0.75, health_floor=0.25, health_recovery=0.05, health_stable_minutes=60, pressure_memory=10, pressure_cpu=40, pressure_minutes=2, pressure_cooldown_minutes=10, heartbeat_gap_seconds=30, seat_failures=2, seat_failure_minutes=60, reclaim_gap_minutes=10, relocate_minutes=10, critical_memory_full=5, critical_gap_seconds=60")
	capacityReport := flags.String("capacity-report", envOrDefault("BEAM_CAPACITY_REPORT", runs.CapacityReportAuto), "the capability report: auto (the capacity summary, run.seat.shared; the legacy per-Worker capability to an AR that cannot read it), summary (the summary, never falling back), workers (the legacy capability and no shared Workers, as before W3)")
	runLogKey := flags.String("run-log-key", envOrDefault("BEAM_RUN_LOG_KEY", "data/orchestrator/run-log-key"), "Ed25519 key signing the run log entries of this orchestrator's seats (created if missing)")
	runPlaneState := flags.String("run-plane-state", "data/orchestrator/run-plane.json", "durable run plane state: a restarted run plane adopts the seats its Workers still run (empty: it cancels them)")
	media := registerMediaFlags(flags)
	_ = flags.Parse(arguments)
	beamCoreNATS.Hotkey = *hotkey
	controlTokenPath := filepath.Join(filepath.Dir(*statePath), "control-token")
	controlToken, err := localauth.ResolveToken(*controlTokenFlag, controlTokenPath)
	if err != nil {
		log.Fatal(err)
	}
	if strings.TrimSpace(*controlTokenFlag) == "" {
		log.Printf("Orchestrator API token: %s", controlTokenPath)
	}
	removeRetiredPaymentState(filepath.Dir(*statePath))
	registryStore := registry.FileStateStore{Path: *statePath}
	resolvedOrchestratorID, generated, err := registry.ResolveOrchestratorID(*orchestratorID, registryStore)
	if err != nil {
		log.Fatal(err)
	}
	orchestrator := orchestratordomain.Orchestrator{OrchestratorID: resolvedOrchestratorID, Hotkey: *hotkey, NetUID: uint32(*netuid), Status: "active", CreatedAt: time.Now()}
	orchestratorRegistry, err := registry.NewWithStore(orchestrator, registryStore)
	if err != nil {
		log.Fatal(err)
	}
	if generated {
		log.Printf("generated and persisted Orchestrator identity orchestrator_id=%s", resolvedOrchestratorID)
	}
	var wcpServer *wcp.Server
	if *wcpAddr != "" {
		if *wcpCert == "" || *wcpKey == "" {
			log.Fatal("WCP TLS certificate and key are required when WCP is enabled")
		}
		journal, journalErr := wcp.OpenFileJournal(*wcpJournal)
		if journalErr != nil {
			log.Fatal(journalErr)
		}
		wcpServer, err = wcp.NewServerWithJournal(orchestrator.OrchestratorID, orchestratorRegistry, 1, journal)
		if err != nil {
			log.Fatal(err)
		}
	}
	var server *orchestratorserver.Server
	var tasks *dispatch.Service
	var rooms *roomtransfer.Service
	var roomWorkloads *roomworkloads.Manager
	if wcpServer != nil {
		server = orchestratorserver.NewWithControl(orchestrator.OrchestratorID, orchestratorRegistry, wcpServer)
		store, storeErr := dispatch.OpenFileStore(*taskState)
		if storeErr != nil {
			log.Fatal(storeErr)
		}
		tasks, err = dispatch.NewService(dispatch.Config{OrchestratorID: orchestrator.OrchestratorID}, orchestratorRegistry, wcpServer, store)
		if err != nil {
			log.Fatal(err)
		}
		server.AttachOrchestration(tasks)
		roomStore, roomErr := roomtransfer.OpenFileStore(*roomTransferState)
		if roomErr != nil {
			log.Fatal(roomErr)
		}
		rooms, roomErr = roomtransfer.NewService(roomtransfer.Config{}, tasks, roomStore)
		if roomErr != nil {
			log.Fatal(roomErr)
		}
		roomWorkloads, roomErr = roomworkloads.OpenManager(*roomWorkloadState, tasks)
		if roomErr != nil {
			log.Fatal(roomErr)
		}
		wireMedia(media, roomWorkloads, wcpServer, server, orchestratorRegistry, *roomWorkloadState)
	} else {
		server = orchestratorserver.New(orchestrator.OrchestratorID, orchestratorRegistry)
	}
	httpServer := &http.Server{Addr: *addr, Handler: localauth.Require(controlToken, server.Handler()), ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	failures := make(chan error, 1)
	fail := func(err error) {
		select {
		case failures <- err:
		default:
		}
		stop()
	}
	if tasks == nil && (beamCoreNATS.Enabled() || tunnelNATS.Enabled()) {
		log.Fatal("WCP must be enabled when a NATS workload connector is configured")
	}
	if *actionRuntime && (tasks == nil || !beamCoreNATS.Enabled()) {
		log.Fatal("--action-runtime needs WCP and the BeamCore NATS connector")
	}
	if *runSeats && !*actionRuntime && runSeatsExplicit(flags) {
		log.Fatal("--run-seats needs --action-runtime (the run plane shares the action session)")
	}
	if tasks != nil {
		if *roomTunnelCoordinatorURL != "" {
			provisioner, provisionerErr := roomsplane.NewRoomTunnelHTTPProvisioner(*roomTunnelCoordinatorURL, nil)
			if provisionerErr != nil {
				log.Fatal(provisionerErr)
			}
			rooms.RegisterProvisioner(provisioner)
			roomWorkloads.RegisterProvisioner(provisioner)
		}
		beamCoreNATS.EnsureStream = *ensureStreams
		tunnelNATS.EnsureStream = *ensureStreams
		var actionConnector *runs.ActionConnector
		var runConnector *runs.RunConnector
		ceiling, ceilingErr := runs.ParseCapacityCeiling(*capacityCeiling)
		if ceilingErr != nil {
			log.Fatalf("--capacity-ceiling: %v", ceilingErr)
		}
		reportMode, reportErr := runs.ParseCapacityReport(*capacityReport)
		if reportErr != nil {
			log.Fatalf("--capacity-report: %v", reportErr)
		}
		tuning, tuningErr := runs.ParseCapacityTuning(*capacityTuning)
		if tuningErr != nil {
			log.Fatalf("--capacity-tuning: %v", tuningErr)
		}
		if *actionRuntime {
			var actionErr error
			actionConnector, actionErr = runs.NewActionConnector(*beamCoreNATS, runs.ActionPolicy{
				Runtimes: strings.Split(*actionRuntimes, ","), TrustLevels: strings.Split(*actionTrustLevels, ","),
				MaxConcurrentActions: *actionMaxConcurrent, ImagePullRegistries: actionImagePullRegistries(*actionImagePull),
				Serve: *runSeats && *runServe, Site: *site, CapacityCeiling: ceiling, CapacityReport: reportMode, NoServeHeads: !*serveHeads,
				CapacityTuning: tuning},
				tasks, orchestratorRegistry)
			if actionErr != nil {
				log.Fatal(actionErr)
			}
			if *runSeats {
				key, keyErr := runs.LoadOrCreateRunLogKey(*runLogKey)
				if keyErr != nil {
					log.Fatal(keyErr)
				}
				var runErr error
				runConnector, runErr = runs.NewRunConnector(*beamCoreNATS, runs.ActionPolicy{
					Runtimes: strings.Split(*actionRuntimes, ","), TrustLevels: strings.Split(*actionTrustLevels, ","),
					ImagePullRegistries: actionImagePullRegistries(*actionImagePull), Serve: *runServe, Site: *site,
					ServeHubOrigins: serveHubOriginList(*serveHubOrigins), CapacityCeiling: ceiling, CapacityReport: reportMode,
					NoServeHeads: !*serveHeads, CapacityTuning: tuning},
					tasks, orchestratorRegistry, wcpServer, key)
				if runErr != nil {
					log.Fatal(runErr)
				}
				if stateErr := runConnector.OpenState(*runPlaneState); stateErr != nil {
					log.Fatalf("--run-plane-state: %v", stateErr)
				}
				actionConnector.AttachRunConnector(runConnector)
				if *workerReachability {
					prober := reachability.NewProber(orchestratorRegistry.Observations, nil, *reachabilityPeriod, 0)
					runConnector.AttachReachability(prober)
					go prober.Run(ctx)
					log.Printf("Worker reachability: circuit endpoints dialled back every %s; classes reported once AR accepts them", *reachabilityPeriod)
				}
				if rooms != nil {

					runConnector.AttachLaneRedeemer(rooms)
				}
				log.Printf("run seats enabled: run.seat advertised, run descriptors from seat_start")
				if reportMode != runs.CapacityReportWorkers {
					log.Printf("shared Workers: serve and lane seats share a Worker within its budget once AR accepts run.seat.shared (ceiling memory=%v vram=%v scratch=%v cpu=%v); capacity report %s",
						ceiling.Memory, ceiling.VRAM, ceiling.Scratch, ceiling.CPU, reportMode)
				}
				if *runServe {
					log.Printf("serve seats enabled: run.serve advertised for the Workers listing it")
				}
			}
		}
		planes, planesErr := controlPlanes(tasks, rooms, roomWorkloads, wcpServer, runConnector)
		if planesErr != nil {
			log.Fatal(planesErr)
		}
		natsConnectors, connectorsErr := newConnectors(tasks, rooms, roomWorkloads, planes.list(), *beamCoreNATS, *tunnelNATS)
		if connectorsErr != nil {
			log.Fatal(connectorsErr)
		}
		server.AttachSessions(natsConnectors.status)
		if natsConnectors.control != nil {
			supervised, supervisionErr := supervisePlanes(ctx, natsConnectors, planes, tasks, roomWorkloads, actionConnector)
			if supervisionErr != nil {
				log.Fatal(supervisionErr)
			}
			server.AttachPlanes(supervised)
		}
		natsConnectors.start(ctx, fail)
		if beamCoreNATS.Enabled() && beamCoreNATS.User == beamCoreNATS.Hotkey {

			go logHumanVerification(ctx, beamCoreNATS.PublicAPIURL, beamCoreNATS.Hotkey, beamCoreNATS.Password, log.Printf)
		}
		if actionConnector != nil {

			go func() {
				log.Printf("starting action runtime connector")
				if err := actionConnector.Run(ctx); err != nil {
					log.Printf("action runtime connector stopped: %v", err)
				}
			}()
		}
		go replayDurable(ctx, tasks, rooms, roomWorkloads)
	}
	if wcpServer != nil {
		certificate, err := tls.LoadX509KeyPair(*wcpCert, *wcpKey)
		if err != nil {
			log.Fatal(err)
		}
		listener, err := net.Listen("tcp", *wcpAddr)
		if err != nil {
			log.Fatal(err)
		}
		tlsListener := tls.NewListener(listener, &tls.Config{
			MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, NextProtos: []string{wcp.ALPN},
		})
		go func() {
			if err := wcpServer.Serve(ctx, tlsListener); err != nil && ctx.Err() == nil {
				log.Printf("WCP server stopped: %v", err)
				fail(fmt.Errorf("WCP server stopped: %w", err))
			}
		}()
		go func() {
			for event := range wcpServer.Results() {
				if tasks != nil {
					if err := tasks.HandleWorkerResult(ctx, event.Result, event.ReceivedAt); err != nil {
						log.Printf("persist/deliver Worker result: %v", err)
					}
				}
				log.Printf("Worker result worker_id=%s workload_id=%s state=%s", event.WorkerID, event.Result.WorkloadID, event.Result.State)
			}
		}()
		go consumeWorkerProgress(ctx, wcpServer.Progress(), func(ctx context.Context, event wcp.ProgressEvent) error {
			if tasks == nil {
				return nil
			}
			return tasks.HandleProgressContext(ctx, event.WorkerID, event.Progress)
		})
		go func() {
			for event := range wcpServer.Checkpoints() {
				if rooms != nil {
					if err := rooms.DeliverCheckpoint(ctx, event.Checkpoint); err != nil {
						log.Printf("persist/deliver room transfer checkpoint: %v", err)
					}
				}
			}
		}()
		go func() {
			for event := range wcpServer.Receipts() {
				log.Printf("Worker receipt worker_id=%s receipt_id=%s type=%s event=%s", event.WorkerID,
					event.Receipt.ReceiptID, event.Receipt.Type, event.Receipt.Event)
			}
		}()
		log.Printf("Beam Orchestrator WCP listening on %s (TLS 1.3)", *wcpAddr)
	}
	go func() {
		<-ctx.Done()
		if roomWorkloads != nil {
			roomWorkloads.StopMedia()
		}
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownContext)
	}()
	log.Printf("Beam Orchestrator %s orchestrator_id=%s listening on %s", version, orchestrator.OrchestratorID, *addr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	select {
	case err := <-failures:
		log.Fatalf("Beam Orchestrator exiting after failure: %v", err)
	default:
	}
}

func removeRetiredPaymentState(stateDir string) {
	for _, name := range []string{"payment-evidence.json", "payment-attestation.key"} {
		path := filepath.Join(stateDir, name)
		if err := os.Remove(path); err == nil {
			log.Printf("removed retired payment state %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove retired payment state %s: %v", path, err)
		}
	}
}

func natsFlags(flags *flag.FlagSet, prefix, environmentPrefix, stream, task, result, durable string) *session.NATSConfig {
	config := &session.NATSConfig{}
	flags.StringVar(&config.URL, prefix+"-nats-url", os.Getenv(environmentPrefix+"_NATS_URL"), prefix+" NATS URL; empty disables this connector")
	flags.StringVar(&config.CredentialsFile, prefix+"-nats-creds", os.Getenv(environmentPrefix+"_NATS_CREDS"), prefix+" NATS credentials file")
	flags.StringVar(&config.Token, prefix+"-nats-token", os.Getenv(environmentPrefix+"_NATS_TOKEN"), prefix+" NATS token")
	flags.StringVar(&config.User, prefix+"-nats-user", os.Getenv(environmentPrefix+"_NATS_USER"), prefix+" NATS user")
	flags.StringVar(&config.Password, prefix+"-nats-password", os.Getenv(environmentPrefix+"_NATS_PASSWORD"), prefix+" NATS password")
	flags.StringVar(&config.Stream, prefix+"-nats-stream", stream, prefix+" JetStream task stream")
	flags.StringVar(&config.TaskSubject, prefix+"-nats-task-subject", task, prefix+" JetStream task subject")
	flags.StringVar(&config.ResultSubject, prefix+"-nats-result-subject", result, prefix+" result request/reply subject")
	flags.StringVar(&config.Durable, prefix+"-nats-durable", durable, prefix+" durable JetStream consumer")
	config.Name = "beam-orchestrator-" + prefix
	return config
}

func runSeatsFlag(flags *flag.FlagSet) *bool {
	setting := strings.ToLower(strings.TrimSpace(os.Getenv("BEAM_RUN_SEATS")))
	enabled := setting == "" || setting == "1" || setting == "true" || setting == "on"
	return flags.Bool("run-seats", enabled, "host distributed run seats on the action session (default on); --run-seats=false or BEAM_RUN_SEATS=false opts out for one release; needs --action-runtime")
}

func runSeatsExplicit(flags *flag.FlagSet) bool {
	explicit := strings.TrimSpace(os.Getenv("BEAM_RUN_SEATS")) != ""
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "run-seats" {
			explicit = true
		}
	})
	return explicit
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: beam-orchestrator <serve|plane|human-verify|version> [options]")
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

const defaultActionImagePull = "ghcr.io,docker.io"

const actionImagePullNone = "none"

func actionImagePullRegistries(value string) []string {
	if strings.EqualFold(strings.TrimSpace(value), actionImagePullNone) {
		return nil
	}
	return imagePullRegistries(value)
}

func serveHubOriginList(value string) []string {
	entries := imagePullRegistries(value)
	origins := modelserve.HubOriginsFrom(value)
	if len(origins) != len(entries) {
		log.Fatalf("--serve-hub-origins: every entry must be an https origin such as https://hub.example.com (got %q)", value)
	}
	return origins
}

func imagePullRegistries(value string) []string {
	var registries []string
	for _, registry := range strings.Split(value, ",") {
		if registry = strings.TrimSpace(registry); registry != "" {
			registries = append(registries, registry)
		}
	}
	return registries
}
