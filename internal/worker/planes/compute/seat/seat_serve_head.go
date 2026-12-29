package seat

import (
	"context"
	"slices"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

var headServeOperations = []string{modelserve.OperationStart, modelserve.OperationCall, modelserve.OperationJob,
	modelserve.OperationCancel, modelserve.OperationStop, modelserve.OperationStatus}

func headSeat(seat runseat.Seat) bool {
	return seat.Serve != nil && seat.Serve.Head && seat.Serve.Shard == nil && lanesSeat(seat)
}

func (s *seatServe) attachHeadLanes(ctx context.Context) *seatFailure {
	lanes, _, failure := s.host.attachLanes(ctx, s.fail)
	if failure != nil {
		return failure
	}

	lanes.byPeriod = true
	s.lanes = lanes
	go lanes.watch(s.ctx)
	go lanes.periods(s.ctx)
	return nil
}

func (s *seatServe) serveOperation(operation string) bool {
	if s.head {
		return slices.Contains(headServeOperations, operation)
	}
	return slices.Contains(serveOperations, operation)
}

func (s *seatServe) statusMode(body map[string]any) {
	if s.head {
		body["mode"] = modelserve.SplitHead
		delete(body, "media")
	}
}
