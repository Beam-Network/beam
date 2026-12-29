package planeapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type extendingHandler struct{ kindHandler }

func (h extendingHandler) ExtendLease(spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	spec.Lease.AssignmentExpiresAt = extension.AssignmentExpiresAt
	return spec, nil
}

func TestExtendReachesThePlaneHandler(t *testing.T) {
	listener, err := Listen(t.TempDir(), "rooms")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "rooms", Secret: listener.Secret()})
		if err != nil {
			return
		}
		_ = Serve(ctx, conn, Plane{Handlers: []runtime.Handler{
			extendingHandler{kindHandler(domain.KindRoomTransfer)}, kindHandler(domain.KindRoomMessage)}})
	}()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "rooms", SessionHooks{})
	go session.Run()
	defer session.Close()
	select {
	case <-session.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the plane never said ready")
	}
	callCtx, cancelCall := context.WithTimeout(ctx, 5*time.Second)
	defer cancelCall()
	later := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	extension := domain.Extension{WorkloadID: "wl", AttemptID: "at", AssignmentExpiresAt: later}
	spec := domain.Spec{WorkloadID: "wl", AttemptID: "at", Kind: domain.KindRoomTransfer}
	extended, err := session.Extend(callCtx, spec, extension)
	if err != nil || !extended.Lease.AssignmentExpiresAt.Equal(later) || extended.WorkloadID != "wl" {
		t.Fatalf("Extend = %+v, %v", extended, err)
	}
	spec.Kind = domain.KindRoomMessage
	if _, err := session.Extend(callCtx, spec, extension); !errors.Is(err, runtime.ErrLeaseExtensionUnsupported) {
		t.Fatalf("Extend of a kind without lease extension = %v", err)
	}
	spec.Kind = domain.KindTunnelTCP
	if _, err := session.Extend(callCtx, spec, extension); err == nil {
		t.Fatal("a kind the plane does not run was extended")
	}
}
