package rooms

import (
	"context"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type NATSConfig = session.NATSConfig

type fakeWCPControl struct{}

func (fakeWCPControl) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{Accepted: true}, nil
}
func (fakeWCPControl) Commit(context.Context, string, domain.Commit) error     { return nil }
func (fakeWCPControl) Cancel(context.Context, string, string, string) error    { return nil }
func (fakeWCPControl) Connected(string) bool                                   { return true }
func (fakeWCPControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (fakeWCPControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }
