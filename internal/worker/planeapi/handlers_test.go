package planeapi

import (
	"context"
	"strings"
	"testing"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type kindHandler domain.Kind

func (h kindHandler) Kind() domain.Kind { return domain.Kind(h) }
func (h kindHandler) Validate(spec domain.Spec) error {
	if spec.WorkloadID == "wl_invalid" {
		return errorString("refused by " + string(h))
	}
	return nil
}
func (h kindHandler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	return domain.Result{Outputs: map[string]string{"kind": string(h)}}, nil
}

type errorString string

func (e errorString) Error() string { return string(e) }

func TestAPlaneOfSeveralKinds(t *testing.T) {
	listener, err := Listen(t.TempDir(), "transfer")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "transfer", Secret: listener.Secret()})
		if err != nil {
			return
		}
		_ = Serve(ctx, conn, Plane{Handlers: []runtime.Handler{kindHandler(domain.KindTransferMultipart), kindHandler(domain.KindTransferDistribute)}})
	}()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "transfer", SessionHooks{})
	go session.Run()
	defer session.Close()
	select {
	case <-session.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the plane never said ready")
	}
	execute := func(kind domain.Kind) (domain.Result, error) {
		spec := domain.Spec{WorkloadID: "wl", AttemptID: "at", Kind: kind}
		initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: kind}
		return session.Execute(workloadcheckpoint.WithManager(ctx, initial, func(domain.Checkpoint) error { return nil }), spec)
	}
	for _, kind := range []domain.Kind{domain.KindTransferMultipart, domain.KindTransferDistribute} {
		result, err := execute(kind)
		if err != nil || result.Outputs["kind"] != string(kind) {
			t.Fatalf("%s: %+v, %v", kind, result, err)
		}
	}
	if _, err := execute(domain.KindTunnelHTTP); err == nil || !strings.Contains(err.Error(), "does not run tunnel.http") {
		t.Fatalf("a kind the plane does not run: %v", err)
	}
	validateContext, cancelValidate := context.WithTimeout(ctx, 5*time.Second)
	defer cancelValidate()
	invalid := domain.Spec{WorkloadID: "wl_invalid", Kind: domain.KindTransferDistribute}
	if err := session.Validate(validateContext, invalid); err == nil || err.Error() != "refused by transfer.distribute" {
		t.Fatalf("validate = %v", err)
	}
	if err := session.Validate(validateContext, domain.Spec{Kind: domain.KindTunnelTCP}); err == nil {
		t.Fatal("a kind the plane does not run validated")
	}
	if err := Serve(ctx, nil, Plane{Handlers: []runtime.Handler{kindHandler(domain.KindTunnelTCP), kindHandler(domain.KindTunnelTCP)}}); err == nil {
		t.Fatal("two handlers of one kind were accepted")
	}
}
