package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type gatedHandler struct{ gate chan struct{} }

func (gatedHandler) Kind() domain.Kind { return domain.KindTransferMultipart }
func (h gatedHandler) Validate(domain.Spec) error {
	<-h.gate
	return nil
}
func (gatedHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestConcurrentOffersOfANewAttemptKeepItsReservation(t *testing.T) {
	gate := make(chan struct{})
	registry := NewRegistry()
	if err := registry.Register(gatedHandler{gate: gate}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	engine, err := NewEngine("worker-1", []string{"transfer.multipart"}, registry, governor, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec := domain.Spec{WorkloadID: "work-1", AttemptID: "a1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindTransferMultipart, Class: domain.ClassJob, RequiredCapabilities: []string{"transfer.multipart"},
		Resources: domain.Resources{MemoryBytes: 128}, Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)},
		Payload: json.RawMessage(`{"parts":[]}`)}
	var wg sync.WaitGroup
	decisions := make(chan Decision, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			decision, err := engine.Offer(ctx, spec)
			if err != nil {
				t.Errorf("offer: %v", err)
			}
			decisions <- decision
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(decisions)
	for decision := range decisions {
		if !decision.Accepted {
			t.Fatalf("decision: %+v", decision)
		}
	}
	if reserved := governor.Snapshot().Reserved; reserved.MemoryBytes != 128 {
		t.Fatalf("reserved after two concurrent offers: %+v, want 128 bytes", reserved)
	}
	if err := engine.Commit(ctx, domain.Commit{WorkloadID: "work-1", AttemptID: "a1", PlanVersion: 1,
		AssignmentToken: "token", AssignmentExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatalf("commit after two concurrent offers: %v", err)
	}
}

type switchHandler struct {
	gated *atomic.Bool
	gate  chan struct{}
}

func (switchHandler) Kind() domain.Kind { return domain.KindTransferMultipart }
func (h switchHandler) Validate(domain.Spec) error {
	if h.gated.Load() {
		<-h.gate
	}
	return nil
}
func (switchHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestCommitWaitsForAFreshOfferOfItsAttempt(t *testing.T) {
	gated, gate := &atomic.Bool{}, make(chan struct{})
	registry := NewRegistry()
	if err := registry.Register(switchHandler{gated: gated, gate: gate}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := NewMemoryStore()
	engine, err := NewEngine("worker-1", []string{"transfer.multipart"}, registry, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec := domain.Spec{WorkloadID: "work-1", AttemptID: "a1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindTransferMultipart, Class: domain.ClassJob, RequiredCapabilities: []string{"transfer.multipart"},
		Resources: domain.Resources{MemoryBytes: 128}, Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)},
		Payload: json.RawMessage(`{"parts":[]}`)}
	if decision, err := engine.Offer(ctx, spec); err != nil || !decision.Accepted {
		t.Fatalf("offer: %+v %v", decision, err)
	}
	gated.Store(true)
	fresh := spec
	fresh.Payload = json.RawMessage(`{"parts":[1]}`)
	offered := make(chan error, 1)
	go func() {
		_, err := engine.Offer(ctx, fresh)
		offered <- err
	}()
	time.Sleep(50 * time.Millisecond)
	committed := make(chan error, 1)
	go func() {
		committed <- engine.Commit(ctx, domain.Commit{WorkloadID: "work-1", AttemptID: "a1", PlanVersion: 1,
			AssignmentToken: "token", AssignmentExpiresAt: time.Now().Add(time.Minute)})
	}()
	select {
	case err := <-committed:
		t.Fatalf("the commit did not wait for the offer that validates: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	if err := <-offered; err != nil {
		t.Fatal(err)
	}
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	record, err := store.Get(spec.Key())
	if err != nil {
		t.Fatal(err)
	}
	if record.State == domain.StateReserved || string(record.Spec.Payload) != `{"parts":[1]}` {
		t.Fatalf("journal after the commit: %s %s", record.State, record.Spec.Payload)
	}
}
