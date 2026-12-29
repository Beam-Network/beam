package subsystem

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Beam-Network/beam/internal/registryauth"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type isolatedTestHandler struct{}

func (isolatedTestHandler) Kind() domain.Kind          { return domain.KindTransferMultipart }
func (isolatedTestHandler) Validate(domain.Spec) error { return nil }
func (isolatedTestHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	workloadprogress.Report(ctx, map[string]string{"phase": "child"})
	if err := workloadcheckpoint.Save(ctx, "beam.test.subsystem/1", map[string]string{"phase": "child"}, map[string]int{"pid": os.Getpid()}); err != nil {
		return domain.Result{}, err
	}
	return domain.Result{Outputs: map[string]string{"pid": strconv.Itoa(os.Getpid())}}, nil
}

type crashingTestHandler struct{}

func (crashingTestHandler) Kind() domain.Kind          { return domain.KindTransferMultipart }
func (crashingTestHandler) Validate(domain.Spec) error { return nil }
func (crashingTestHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	if _, ok, _ := workloadcheckpoint.Current(ctx, "beam.test.crash/1", nil); !ok {
		if err := workloadcheckpoint.Save(ctx, "beam.test.crash/1", map[string]string{"phase": "before_crash"}, map[string]bool{"restart": true}); err != nil {
			return domain.Result{}, err
		}
		os.Exit(3)
	}
	return domain.Result{Outputs: map[string]string{"resumed": "true"}}, nil
}

func TestSubsystemHelperProcess(t *testing.T) {
	if os.Getenv("BEAM_TEST_SUBSYSTEM_HELPER") != "1" {
		return
	}
	var handler interface {
		Kind() domain.Kind
		Validate(domain.Spec) error
		Execute(context.Context, domain.Spec) (domain.Result, error)
	} = isolatedTestHandler{}
	if os.Getenv("BEAM_TEST_SUBSYSTEM_CRASH") == "1" {
		handler = crashingTestHandler{}
	}
	err := ServeOne(context.Background(), handler, os.Stdin, os.Stdout)
	if err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestProcessHandlerRestartsFromChildCheckpoint(t *testing.T) {
	var launches atomic.Int64
	handler := &ProcessHandler{delegate: crashingTestHandler{}, command: func(ctx context.Context, _ domain.Kind, _ string) (*exec.Cmd, error) {
		launches.Add(1)
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=TestSubsystemHelperProcess")
		command.Env = append(os.Environ(), "BEAM_TEST_SUBSYSTEM_HELPER=1", "BEAM_TEST_SUBSYSTEM_CRASH=1")
		return command, nil
	}}
	spec := domain.Spec{WorkloadID: "work", AttemptID: "attempt", Kind: domain.KindTransferMultipart, Payload: json.RawMessage(`{}`)}
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	ctx := workloadcheckpoint.WithManager(context.Background(), initial, func(domain.Checkpoint) error { return nil })
	result, err := handler.Execute(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outputs["resumed"] != "true" || launches.Load() != 2 {
		t.Fatalf("result=%+v launches=%d", result, launches.Load())
	}
}

func TestProcessHandlerExecutesAndCheckpointsOutsideParent(t *testing.T) {
	handler := &ProcessHandler{delegate: isolatedTestHandler{}, command: func(ctx context.Context, _ domain.Kind, _ string) (*exec.Cmd, error) {
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=TestSubsystemHelperProcess")
		command.Env = append(os.Environ(), "BEAM_TEST_SUBSYSTEM_HELPER=1")
		return command, nil
	}}
	spec := domain.Spec{WorkloadID: "work", AttemptID: "attempt", Kind: domain.KindTransferMultipart, Payload: json.RawMessage(`{}`)}
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	var saved domain.Checkpoint
	ctx := workloadcheckpoint.WithManager(context.Background(), initial, func(value domain.Checkpoint) error {
		saved = value
		return nil
	})
	result, err := handler.Execute(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outputs["pid"] == strconv.Itoa(os.Getpid()) {
		t.Fatal("handler executed in the parent process")
	}
	if saved.Schema != "beam.test.subsystem/1" || saved.Sequence != 1 {
		t.Fatalf("checkpoint was not imported: %+v", saved)
	}
}

func TestBuildHandlerIsolatesSourceDigests(t *testing.T) {
	handler, err := BuildHandler(domain.KindTransferSourceDigest, Config{ControlToken: "secret"}.ForKind(domain.KindTransferSourceDigest))
	if err != nil || handler.Kind() != domain.KindTransferSourceDigest {
		t.Fatalf("source digest has no isolated handler: %v", err)
	}
	if config := (Config{ControlToken: "secret"}).ForKind(domain.KindTransferSourceDigest); config.ControlToken != "" {
		t.Fatal("source digest subprocess received unrelated configuration")
	}
}

func TestRegistryCredentialsReachRunSeatSubprocessOnly(t *testing.T) {
	handler, err := NewProcessHandler(isolatedTestHandler{}, Config{RegistryAuthInline: "ghcr.io=bot:pull-secret"})
	if err != nil {
		t.Fatal(err)
	}
	carries := func(kind domain.Kind) bool {
		command, err := handler.command(context.Background(), kind, "e30")
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(command.Env, registryauth.Environment+"=ghcr.io=bot:pull-secret")
	}
	if !carries(domain.KindRunSeat) {
		t.Fatal("the run seat subprocess pulls images: it needs the operator's credentials")
	}
	for _, kind := range []domain.Kind{domain.KindTransferMultipart, domain.KindRoomMedia, domain.KindRunSignal} {
		if carries(kind) {
			t.Fatalf("%s got the registry credentials", kind)
		}
	}

	config := Config{ActionRegistryAuthFile: "/etc/beam/registry-auth.json", RegistryAuthInline: "ghcr.io=bot:pull-secret"}
	if encoded, _ := json.Marshal(config); strings.Contains(string(encoded), "pull-secret") {
		t.Fatal("the serialized subsystem configuration carries the inline credentials")
	}
	if config.ForKind(domain.KindRunSeat).ActionRegistryAuthFile != "/etc/beam/registry-auth.json" ||
		config.ForKind(domain.KindTransferMultipart).ActionRegistryAuthFile != "" {
		t.Fatal("the credentials file path reaches the wrong subsystems")
	}
}
