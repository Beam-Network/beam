package transfers

import (
	"context"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type NATSConfig = session.NATSConfig

type testControl struct {
	*Plane
	session *session.Control
}

func (control testControl) capabilityManifest(now time.Time) contracts.CapabilityManifest {
	return control.session.CapabilityManifest(now)
}

func newTestControl(t *testing.T, config NATSConfig, connection *sessiontest.FakeConn, tasks *dispatch.Service,
	relays StorageProbeRelayLink) testControl {
	t.Helper()
	plane, err := New(tasks, relays)
	if err != nil {
		t.Fatal(err)
	}
	var conn session.ControlConn
	if connection != nil {
		conn = connection
	}
	control := session.NewControl(config, conn, plane)
	plane.control.Store(control)
	return testControl{Plane: plane, session: control}
}

func beamCorePayload(t *testing.T, payload map[string]any) []byte {
	t.Helper()
	return sessiontest.Payload(t, payload)
}

type fakeWCPControl struct{}

func (fakeWCPControl) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{Accepted: true}, nil
}
func (fakeWCPControl) Commit(context.Context, string, domain.Commit) error     { return nil }
func (fakeWCPControl) Cancel(context.Context, string, string, string) error    { return nil }
func (fakeWCPControl) Connected(string) bool                                   { return true }
func (fakeWCPControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (fakeWCPControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }
