package compute

import (
	"context"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type settler interface {
	Settled() <-chan struct{}
}

type gpuHold struct {
	*computeseat.SeatHandler
	gate settler
}

var _ planeapi.ResumedValidator = gpuHold{}

func (h gpuHold) ValidateResumed(ctx context.Context, spec domain.Spec) error {
	if spec.Resources.GPUCount > 0 {
		timer := time.NewTimer(gpuSettleWait)
		defer timer.Stop()
		select {
		case <-h.gate.Settled():
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return h.Validate(spec)
}
