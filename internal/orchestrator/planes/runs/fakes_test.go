package runs

import (
	"context"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type NATSConfig = session.NATSConfig

type hybridCapabilityTransport struct{}

func (hybridCapabilityTransport) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	panic("unexpected offer")
}
func (hybridCapabilityTransport) Commit(context.Context, string, domain.Commit) error {
	panic("unexpected commit")
}
func (hybridCapabilityTransport) Cancel(context.Context, string, string, string) error {
	panic("unexpected cancel")
}
func (hybridCapabilityTransport) Connected(string) bool { return true }
func (hybridCapabilityTransport) UpsertCircuit(context.Context, circuit.Plan) error {
	panic("unexpected circuit")
}
func (hybridCapabilityTransport) RevokeCircuit(context.Context, circuit.Revocation) error {
	panic("unexpected revocation")
}
func (hybridCapabilityTransport) Redeem(context.Context, roomtransfer.RedeemRequest) (contracts.TunnelLease, error) {
	panic("unexpected lease")
}
func (hybridCapabilityTransport) SubmitRoomTaskResult(context.Context, contracts.RoomTaskResult) error {
	panic("unexpected result")
}
