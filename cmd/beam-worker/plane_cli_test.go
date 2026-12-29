//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func planeCLI(t *testing.T, address, statePath string, arguments ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := planeCommand(append(arguments, "--addr", address, "--state", statePath), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPlaneCommandDrivesThePlaneProcesses(t *testing.T) {
	dir := t.TempDir()
	capabilities := []string{"transfer.multipart", "room.media", "tunnel.http"}
	media, tunnels := node.NewWorkloads("media"), node.NewWorkloads("tunnels")
	specs := []node.PlaneSpec{
		{Name: "media", Capabilities: []string{"room.media"}, Face: media, Config: func() (any, error) { return map[string]string{}, nil }},
		{Name: "tunnels", Capabilities: []string{"tunnel.http"}, Face: tunnels, Config: func() (any, error) { return map[string]string{}, nil }},
	}
	host, err := node.NewHost(node.HostConfig{Capabilities: capabilities, SocketDir: filepath.Join(t.TempDir(), "planes"),
		Supervisor: planes.Config{MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, Logf: func(string, ...any) {}},
		Logf:       func(string, ...any) {}, Disabled: []string{"tunnels"},
		Process: func(process *node.Process) {
			process.Executable, process.Arguments = os.Args[0], []string{"-test.run=^TestHelperRoomsPlaneProcess$"}
			process.Environment = append(os.Environ(), "BEAM_TEST_ROOMS_PLANE="+process.Name, "BEAM_TEST_PLANE_DIR="+dir)
			process.ReadyTimeout, process.Stdout, process.Stderr = 30*time.Second, io.Discard, io.Discard
		}}, specs...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()
	operator := &planeOperator{processes: specs, capabilities: capabilities, processOff: []string{"tunnels"}}
	operator.host.Store(host)

	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, capabilities, runtime.NewRegistry(), governor, store)
	workerServer, err := server.New(identity, capabilities, engine, governor, store, "plane-token")
	if err != nil {
		t.Fatal(err)
	}
	workerServer.AttachPlanes(operator)
	api := httptest.NewServer(workerServer.Handler())
	defer api.Close()
	address := strings.TrimPrefix(api.URL, "http://")
	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "workloads.json")
	if err := os.WriteFile(filepath.Join(stateDir, "control-token"), []byte("plane-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := planeCLI(t, address, statePath, "status")
	if code != 0 {
		t.Fatalf("status: %d %s", code, errOut)
	}
	mediaPID := planePIDs(t, dir, "media")[0]
	flat := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{"PLANE MODE STATE PID", "transfer integrated ready", "media process ready " + strconv.Itoa(mediaPID),
		"tunnels process disabled", node.ReasonDisabledAtStartup, "tunnels: capabilities tunnel.http; advertised none"} {
		if !strings.Contains(flat, want) {
			t.Fatalf("status lacks %q:\n%s", want, out)
		}
	}
	code, out, _ = planeCLI(t, address, statePath, "status", "media", "--json")
	var listed server.PlanesReply
	if code != 0 || json.Unmarshal([]byte(out), &listed) != nil || len(listed.Planes) != 1 || listed.Planes[0].PID != mediaPID {
		t.Fatalf("status media --json: %d %s", code, out)
	}

	if code, out, errOut = planeCLI(t, address, statePath, "enable", "tunnels"); code != 0 || !strings.Contains(out, "tunnels") {
		t.Fatalf("enable tunnels: %d %s %s", code, out, errOut)
	}
	waitFor(t, "tunnels ready", func() bool {
		status, _ := host.Status("tunnels")
		return status.State == "ready"
	})
	if got := host.Planes().Capabilities(); !slices.Equal(got, capabilities) {
		t.Fatalf("advertised after enable: %v", got)
	}

	if code, out, errOut = planeCLI(t, address, statePath, "drain", "media", "--wait", "--timeout", "1m"); code != 0 ||
		!strings.Contains(strings.Join(strings.Fields(out), " "), "media process disabled - 0 0") || !strings.Contains(out, planes.ReasonDrained) {
		t.Fatalf("drain media --wait: %d\n%s%s", code, out, errOut)
	}
	if got := host.Planes().Capabilities(); slices.Contains(got, "room.media") {
		t.Fatalf("a drained plane is advertised: %v", got)
	}
	if code, out, errOut = planeCLI(t, address, statePath, "disable", "tunnels"); code != 0 || !strings.Contains(out, "disabled") {
		t.Fatalf("disable tunnels: %d %s %s", code, out, errOut)
	}
	if code, _, errOut = planeCLI(t, address, statePath, "disable", "transfer"); code != 1 ||
		!strings.Contains(errOut, "runs in the Worker process") || !strings.Contains(errOut, "HTTP 409") {
		t.Fatalf("disable an integrated plane: %d %s", code, errOut)
	}
	if code, _, errOut = planeCLI(t, address, statePath, "enable", "video"); code != 1 || !strings.Contains(errOut, "HTTP 404") {
		t.Fatalf("enable an unknown plane: %d %s", code, errOut)
	}
	var stdout, stderr bytes.Buffer
	if code := planeCommand([]string{"status", "--addr", address, "--control-token", "wrong"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "unauthorized") {
		t.Fatalf("wrong token: %d %s", code, stderr.String())
	}
	if code := planeCommand([]string{"drain"}, &stdout, &stderr); code != 2 {
		t.Fatalf("drain without a plane: %d", code)
	}
	if code := planeCommand([]string{"status", "--addr", address, "--state", filepath.Join(t.TempDir(), "workloads.json")}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "no --control-token") {
		t.Fatalf("no token file: %d %s", code, stderr.String())
	}
}
