package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type extendingHandler struct{ testHandler }

func (extendingHandler) ExtendLease(spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	spec.Lease.AssignmentExpiresAt = extension.AssignmentExpiresAt
	return spec, nil
}

func TestLeaseContextEndsAtItsDeadlineUnlessExtendedOrCancelled(t *testing.T) {
	expired, cancelExpired := newLeaseContext(context.Background(), time.Now().Add(50*time.Millisecond))
	defer cancelExpired()
	<-expired.Done()
	if !errors.Is(expired.Err(), context.DeadlineExceeded) || expired.extend(time.Now().Add(time.Minute)) {
		t.Fatalf("an unextended lease must end at its deadline and stay ended: %v", expired.Err())
	}
	extended, cancelExtended := newLeaseContext(context.Background(), time.Now().Add(100*time.Millisecond))
	if !extended.extend(time.Now().Add(time.Minute)) {
		t.Fatal("a running lease must accept a later deadline")
	}
	time.Sleep(200 * time.Millisecond)
	if extended.Err() != nil {
		t.Fatalf("an extended lease ended at its first deadline: %v", extended.Err())
	}
	cancelExtended()
	if !errors.Is(extended.Err(), context.Canceled) {
		t.Fatalf("a cancelled lease must end as cancelled: %v", extended.Err())
	}
}

func TestEngineExtendMovesARunningWorkloadsDeadlineAndPersistsIt(t *testing.T) {
	for _, test := range []struct {
		name     string
		handler  Handler
		later    time.Duration
		extended bool
		err      error
	}{
		{"a later expiry moves the deadline", extendingHandler{testHandler{kind: domain.KindRoomMessage}}, 5 * time.Second, true, nil},
		{"an earlier expiry changes nothing", extendingHandler{testHandler{kind: domain.KindRoomMessage}}, -100 * time.Millisecond, false, nil},
		{"a handler without lease extension refuses", testHandler{kind: domain.KindRoomMessage}, 5 * time.Second, false, ErrLeaseExtensionUnsupported},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.Register(test.handler); err != nil {
				t.Fatal(err)
			}
			governor, _ := resources.NewGovernor(domain.Resources{})
			store := NewMemoryStore()
			engine, err := NewEngine("worker-1", []string{"room.message"}, registry, governor, store)
			if err != nil {
				t.Fatal(err)
			}
			expires := time.Now().Add(300 * time.Millisecond)
			record := Record{Spec: domain.Spec{WorkloadID: "lane", AttemptID: "attempt-1", Kind: domain.KindRoomMessage,
				Lease: domain.Lease{AssignmentExpiresAt: expires}}, State: domain.StateRunning}
			if err := store.Create(record); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := newLeaseContext(context.Background(), expires)
			defer cancel()
			engine.leases[record.Spec.Key()] = ctx
			later := expires.Add(test.later)
			err = engine.Extend(domain.Extension{WorkloadID: "lane", AttemptID: "attempt-1", AssignmentExpiresAt: later})
			if !errors.Is(err, test.err) {
				t.Fatalf("extension error = %v, want %v", err, test.err)
			}
			persisted, _ := store.Get(record.Spec.Key())
			deadline, _ := ctx.Deadline()
			if test.extended != persisted.Spec.Lease.AssignmentExpiresAt.Equal(later) || test.extended != deadline.Equal(later) {
				t.Fatalf("persisted expiry %v and deadline %v after extending to %v", persisted.Spec.Lease.AssignmentExpiresAt, deadline, later)
			}
			time.Sleep(time.Until(expires) + 150*time.Millisecond)
			if test.extended != (ctx.Err() == nil) {
				t.Fatalf("workload context after its first deadline: %v", ctx.Err())
			}
		})
	}
}
