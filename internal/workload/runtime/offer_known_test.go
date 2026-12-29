package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var errPlaneDown = errors.New("plane is not ready")

type planeHandler struct {
	down      *atomic.Bool
	validated *atomic.Int32
}

func (planeHandler) Kind() domain.Kind { return domain.KindTransferMultipart }
func (h planeHandler) Validate(domain.Spec) error {
	h.validated.Add(1)
	if h.down.Load() {
		return errPlaneDown
	}
	return nil
}
func (planeHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestOfferOfAKnownAttemptSkipsThePlanesValidation(t *testing.T) {
	down, validated := &atomic.Bool{}, &atomic.Int32{}
	registry := NewRegistry()
	if err := registry.Register(planeHandler{down: down, validated: validated}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	engine, err := NewEngine("worker-1", []string{"transfer.multipart"}, registry, governor, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec := func(attempt, payload string) domain.Spec {
		return domain.Spec{WorkloadID: "work-1", AttemptID: attempt, Identity: domain.Identity{WorkerID: "worker-1"},
			Kind: domain.KindTransferMultipart, Class: domain.ClassJob, RequiredCapabilities: []string{"transfer.multipart"},
			Resources: domain.Resources{MemoryBytes: 128}, Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)},
			Payload: json.RawMessage(payload)}
	}
	first := spec("attempt-1", `{"parts":[]}`)
	if decision, err := engine.Offer(ctx, first); err != nil || !decision.Accepted {
		t.Fatalf("first offer: %+v %v", decision, err)
	}
	if validated.Load() != 1 {
		t.Fatalf("the first offer was validated %d times, want 1", validated.Load())
	}

	down.Store(true)

	if decision, err := engine.Offer(ctx, first); err != nil || !decision.Accepted {
		t.Fatalf("re-sent offer of a reserved attempt while the plane is down: %+v %v", decision, err)
	}

	if decision, err := engine.Offer(ctx, spec("attempt-1", `{"parts":[1]}`)); !errors.Is(err, errPlaneDown) || decision.Accepted {
		t.Fatalf("fresh spec of a reserved attempt while the plane is down: %+v %v", decision, err)
	}

	if decision, err := engine.Offer(ctx, spec("attempt-2", `{"parts":[]}`)); !errors.Is(err, errPlaneDown) || decision.Accepted {
		t.Fatalf("new attempt while the plane is down: %+v %v", decision, err)
	}

	down.Store(false)
	if err := engine.Commit(ctx, domain.Commit{WorkloadID: first.WorkloadID, AttemptID: first.AttemptID, PlanVersion: 1,
		AssignmentToken: "token", AssignmentExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	before := validated.Load()

	for range 2 {
		if decision, err := engine.Offer(ctx, first); err != nil || !decision.Accepted {
			t.Fatalf("re-sent offer of a committed attempt while the plane is down: %+v %v", decision, err)
		}
	}
	if validated.Load() != before {
		t.Fatalf("re-sent offers of a known attempt reached the plane's validation (%d calls)", validated.Load()-before)
	}
	if reserved := governor.Snapshot().Reserved; reserved.MemoryBytes != 128 {
		t.Fatalf("reserved %+v, want the one attempt's 128 bytes", reserved)
	}
}
