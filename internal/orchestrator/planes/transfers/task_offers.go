package transfers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	beamcoreadapter "github.com/Beam-Network/beam/internal/workload/adapters/beamcore"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (p *Plane) handleTaskOfferBatch(ctx context.Context, encoded []byte) error {
	payload, err := session.DecodePayload(encoded, "task_offer_batch")
	if err != nil {
		return err
	}
	var batch beamcoreadapter.TaskOfferBatch
	if err := json.Unmarshal(payload, &batch); err != nil {
		return err
	}
	if batch.BatchID == "" || len(batch.Offers) == 0 {
		return errors.New("BeamCore task offer batch is empty")
	}
	if p.tasks.BatchCancelled(batch.BatchID) {
		return errors.New("batch_cancelled")
	}

	receivedAt := time.Now()
	timeout := time.Duration(batch.AssignmentTimeoutMS) * time.Millisecond
	specs := make([]domain.Spec, 0, len(batch.Offers))
	offers := make(map[string]struct{}, len(batch.Offers))
	for _, offer := range batch.Offers {
		if _, duplicate := offers[offer.OfferID]; duplicate {
			return errors.New("duplicate task offer identity")
		}
		offers[offer.OfferID] = struct{}{}
		spec, err := beamcoreadapter.ToWorkload(offer, timeout, receivedAt)
		if err != nil {
			return err
		}
		specs = append(specs, spec)
	}

	var failures []error
	for _, spec := range specs {
		if _, err := p.tasks.Dispatch(ctx, dispatch.DispatchRequest{
			Source: dispatch.SourceBeamCore, ExternalID: spec.AttemptID, BatchID: batch.BatchID, TransferID: batch.TransferID, Spec: spec,
		}); err != nil {
			failures = append(failures, fmt.Errorf("offer %s: %w", spec.AttemptID, err))
		}
	}
	return errors.Join(failures...)
}

func (p *Plane) handleTaskOfferBatchCancel(ctx context.Context, encoded []byte) error {
	encoded, err := session.DecodePayload(encoded, "task_offer_batch_cancel")
	if err != nil {
		return err
	}
	var payload struct {
		BatchIDs []string `json:"batch_ids"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return err
	}
	if len(payload.BatchIDs) == 0 || p.tasks == nil {
		return errors.New("invalid batch cancellation")
	}
	for _, batchID := range payload.BatchIDs {
		if strings.TrimSpace(batchID) == "" {
			return errors.New("invalid batch cancellation")
		}
	}
	return p.tasks.CancelBatches(ctx, payload.BatchIDs)
}

func (p *Plane) submitTaskResult(ctx context.Context, control *session.Control, record dispatch.Record, result domain.Result) error {
	payload, err := taskOfferResult(record, result)
	if err != nil {
		return err
	}
	reply, err := control.RequestReply(ctx, "task_offer_result", payload)
	if err != nil {
		return err
	}
	var acknowledgement taskOfferResultAcknowledgement
	if err := json.Unmarshal(reply, &acknowledgement); err != nil {
		return err
	}
	return taskOfferResultDisposition(acknowledgement)
}
