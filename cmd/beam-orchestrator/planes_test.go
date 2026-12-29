package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/localauth"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	orchestratorserver "github.com/Beam-Network/beam/internal/orchestrator/server"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type noWorkers struct{}

var errNoWorker = errors.New("no Worker")

func (noWorkers) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{}, errNoWorker
}
func (noWorkers) Commit(context.Context, string, domain.Commit) error     { return errNoWorker }
func (noWorkers) Cancel(context.Context, string, string, string) error    { return errNoWorker }
func (noWorkers) Connected(string) bool                                   { return false }
func (noWorkers) UpsertCircuit(context.Context, circuit.Plan) error       { return errNoWorker }
func (noWorkers) RevokeCircuit(context.Context, circuit.Revocation) error { return errNoWorker }

func supervisedOrchestrator(t *testing.T) (*supervision.Planes, *session.BeamCoreConnector, *roomworkloads.Manager) {
	t.Helper()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, noWorkers{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	roomWorkloads, err := roomworkloads.OpenManager(t.TempDir(), tasks)
	if err != nil {
		t.Fatal(err)
	}
	configured, err := controlPlanes(tasks, nil, roomWorkloads, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	built, err := newConnectors(tasks, nil, roomWorkloads, configured.list(),
		session.NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1", GatewayURL: "https://orchestrator.test"}, session.NATSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	supervised, err := supervisePlanes(ctx, built, configured, tasks, roomWorkloads, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		supervised.Stop()
	})
	for _, name := range []string{"transfers", "rooms", "media"} {
		awaitPlane(t, supervised, name, func(status supervision.Status) bool { return status.State == planes.StateReady })
	}
	return supervised, built.control, roomWorkloads
}

func awaitPlane(t *testing.T, supervised *supervision.Planes, name string, ok func(supervision.Status) bool) supervision.Status {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _ := supervised.Status(name)
		if ok(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plane %s: %+v", name, status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func attachedFamilies(control *session.BeamCoreConnector) []session.ControlFamily {
	var attached []session.ControlFamily
	for _, status := range control.Families() {
		if status.Attached {
			attached = append(attached, status.Family)
		}
	}
	return attached
}

func TestMediaPanicGoesThroughTheSupervisor(t *testing.T) {
	supervised, control, roomWorkloads := supervisedOrchestrator(t)
	every := []session.ControlFamily{session.FamilyTransfers, session.FamilyRoomWorkloads, session.FamilyMedia}
	if got := attachedFamilies(control); !slices.Equal(got, every) {
		t.Fatalf("attached at start: %v, want %v", got, every)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer roomWorkloads.RecoverMediaPanic("capacity reports")
		panic("capacity report broke")
	}()
	<-done
	awaitPlane(t, supervised, "media", func(status supervision.Status) bool { return status.State == planes.StateCrashed })
	if roomWorkloads.MediaRunning() || !roomWorkloads.MediaWithheld() {
		t.Fatal("media runs or takes nodes while its plane is crashed")
	}
	if got := attachedFamilies(control); !slices.Equal(got, []session.ControlFamily{session.FamilyTransfers, session.FamilyRoomWorkloads}) {
		t.Fatalf("attached while media is crashed: %v", got)
	}
	status := awaitPlane(t, supervised, "media", func(status supervision.Status) bool {
		return status.State == planes.StateReady && status.Restarts == 1
	})
	if !roomWorkloads.MediaRunning() || roomWorkloads.MediaWithheld() || status.Crashes != 1 ||
		!strings.Contains(status.LastError, "capacity report broke") {
		t.Fatalf("restarted media: running %t, %+v", roomWorkloads.MediaRunning(), status)
	}
	if got := attachedFamilies(control); !slices.Equal(got, every) {
		t.Fatalf("attached after the restart: %v", got)
	}
}

func TestPlaneCommand(t *testing.T) {
	supervised, control, roomWorkloads := supervisedOrchestrator(t)
	server := orchestratorserver.New("orch", nil)
	server.AttachPlanes(supervised)
	api := httptest.NewServer(localauth.Require("secret-token", server.Handler()))
	defer api.Close()
	addr := strings.TrimPrefix(api.URL, "http://")
	run := func(arguments ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := planeCommand(arguments, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	code, out, errOut := run("status", "--addr", addr, "--control-token", "secret-token")
	if code != 0 || !strings.Contains(out, "media") || !strings.Contains(out, "transfers") || !strings.Contains(out, "ready") {
		t.Fatalf("status: %d %q %q", code, out, errOut)
	}
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "control-token"), []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run("disable", "media", "--addr", addr, "--state", filepath.Join(stateDir, "registry.json"))
	if code != 0 || !strings.Contains(out, "disabled") {
		t.Fatalf("disable: %d %q %q", code, out, errOut)
	}
	if !roomWorkloads.MediaWithheld() || slices.Contains(attachedFamilies(control), session.FamilyMedia) {
		t.Fatal("a disabled media plane is still advertised")
	}
	if !roomWorkloads.MediaRunning() {
		t.Fatal("disabling the media plane stopped the media part (its upstream, topology and certificate paths)")
	}
	code, out, errOut = run("status", "media", "--addr", addr, "--control-token", "secret-token", "--json")
	if code != 0 || !strings.Contains(out, `"state":"disabled"`) || strings.Contains(out, `"name":"rooms"`) {
		t.Fatalf("status media --json: %d %q %q", code, out, errOut)
	}
	if code, _, _ := run("enable", "media", "--addr", addr, "--control-token", "secret-token"); code != 0 {
		t.Fatalf("enable: %d", code)
	}
	awaitPlane(t, supervised, "media", func(status supervision.Status) bool { return status.State == planes.StateReady })
	if !roomWorkloads.MediaRunning() || roomWorkloads.MediaWithheld() || !slices.Contains(attachedFamilies(control), session.FamilyMedia) {
		t.Fatal("an enabled media plane is not advertised again")
	}

	for _, tc := range []struct {
		arguments []string
		code      int
		message   string
	}{
		{[]string{"status", "--addr", addr, "--control-token", "wrong"}, 1, "unauthorized"},
		{[]string{"drain", "nope", "--addr", addr, "--control-token", "secret-token"}, 1, "no such plane"},
		{[]string{"status", "--addr", addr, "--state", filepath.Join(t.TempDir(), "registry.json")}, 1, "no --control-token"},
		{[]string{"disable", "--addr", addr}, 2, "usage"},
		{[]string{"restart", "media", "--addr", addr, "--control-token", "secret-token"}, 2, "usage"},
	} {
		code, _, errOut := run(tc.arguments...)
		if code != tc.code || !strings.Contains(errOut, tc.message) {
			t.Fatalf("%v: %d %q, want %d with %q", tc.arguments, code, errOut, tc.code, tc.message)
		}
	}
}
