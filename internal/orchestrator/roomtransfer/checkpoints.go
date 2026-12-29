package roomtransfer

import (
	"context"
	"errors"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (s *Service) deliverCheckpoint(ctx context.Context, batch contracts.RoomTaskOfferBatch, lane LaneRecord) error {
	checkpoint := lane.Checkpoint
	if checkpoint == nil || !checkpoint.Pending {
		return nil
	}
	if lane.State != LaneDispatched || !s.config.Now().Before(batch.OfferExpiresAt) {
		checkpoint.Pending = false
		checkpoint.Error = "room checkpoint assignment ended before delivery"
	} else if err := s.submitResult(ctx, &lane, checkpoint.Result); err != nil {
		checkpoint.Error = err.Error()
		var terminal *dispatch.TerminalDeliveryError
		checkpoint.Pending = !errors.As(err, &terminal)
		return errors.Join(err, s.saveLane(batch.BatchID, lane))
	} else {
		result := checkpoint.Result
		lane.SourceReceipts, lane.TargetReceipts, lane.FinalTargetReceipts = result.SourceReceipts, result.TargetReceipts, result.FinalTargetReceipts
		lane.StorageResults, lane.SourceReads = result.StorageResults, result.SourceReads
		checkpoint.Pending, checkpoint.Error = false, ""
	}
	return s.saveLane(batch.BatchID, lane)
}

func (s *Service) replayCheckpoints(ctx context.Context, batchID string) {
	record, ok := s.store.Get(batchID)
	if !ok {
		return
	}
	for laneID := range record.Lanes {
		if ctx.Err() != nil {
			return
		}
		lock := s.laneLock(batchID, laneID)
		lock.Lock()

		if current, found := s.store.Get(batchID); found {
			_ = s.deliverCheckpoint(ctx, current.Batch, current.Lanes[laneID])
		}
		lock.Unlock()
	}
}
