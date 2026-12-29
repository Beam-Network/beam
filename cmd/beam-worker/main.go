package main

import (
	"context"
	"crypto/ed25519"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	versioninfo "github.com/Beam-Network/beam/internal/version"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/domain"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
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
	case "subsystem":
		serveSubsystem(os.Args[2:])
	case "plane":
		planeEntry(os.Args[2:])
	case "human-verify":
		os.Exit(humanVerifyCommand(os.Args[2:], os.Stdout, os.Stderr))
	case "doctor":
		doctor(os.Args[2:])
	case "node-id":
		printNodeID(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func serve(arguments []string) {
	rt := startWorker(parseWorkerFlags(arguments))
	rt.applyStartupPlanes()

	defer rt.host.close()
	f := rt.flags
	rt.transfer = setupTransferPlane(rt.host, f, rt.capabilities, rt.identity.WorkerID, rt.circuits)
	rt.compute = setupComputePlane(rt.host, f, rt.capabilities, rt.identity.NodeID, rt.actionMaxPids, rt.registryAuth, rt.circuits)
	rt.tunnelsMode = setupTunnelsPlane(rt.host, f, rt.capabilities)
	rt.media = setupMediaPlane(rt.host, f, rt.capabilities, rt.mediaConfig)
	rt.rooms = prepareRoomsPlane(f, rt.capabilities)
	var shared *roomworkloadhandlers.DirectServer
	rt.capabilities, shared = setupDirectListener(rt.host, f, rt.capabilities, rt.compute, rt.rooms)
	setupRoomsPlane(rt.host, rt.rooms, rt.capabilities, shared)
	rt.run()
}

func serveSubsystem(arguments []string) {
	flags := flag.NewFlagSet("subsystem", flag.ExitOnError)
	kind := flags.String("kind", "", "single workload kind served by this subprocess")
	_ = flags.Parse(arguments)
	config, err := subsystem.ConfigFromEnvironment()
	if err != nil {
		log.Fatal(err)
	}
	handler, err := subsystem.BuildHandler(domain.Kind(*kind), config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := subsystem.ServeOne(ctx, handler, os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envIntOrDefault(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envDurationOrDefault(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func doctor(arguments []string) {
	flags := flag.NewFlagSet("doctor", flag.ExitOnError)
	workerID := flags.String("worker-id", os.Getenv("BEAM_WORKER_ID"), "canonical BeamCore worker_id")
	_ = flags.Parse(arguments)
	if *workerID == "" {
		log.Fatal("BEAM_WORKER_ID or --worker-id is required")
	}
	fmt.Printf("ok: worker_id=%s version=%s\n", *workerID, version)
}

func printNodeID(arguments []string) {
	flags := flag.NewFlagSet("node-id", flag.ExitOnError)
	nodeKeyPath := flags.String("node-key", "data/worker/node.key", "Ed25519 WCP node key")
	_ = flags.Parse(arguments)
	privateKey, err := wcp.LoadOrCreateNodeKey(*nodeKeyPath)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(wcp.NodeID(privateKey.Public().(ed25519.PublicKey)))
}

func splitList(value string) []string {
	var result []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: beam-worker <serve|plane status|enable|disable|drain|human-verify|doctor|node-id|version> [options]")
}
