package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

func (a *ActionConnector) reply(ackType string, ack any) {
	data, err := actionrun.Encode(ack)
	if err != nil {
		log.Printf("encode %s: %v", ackType, err)
		return
	}
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if err := conn.Publish(a.subject("orch", ackType), data); err != nil {
		log.Printf("publish %s: %v", ackType, err)
	}
}

func (a *ActionConnector) request(ctx context.Context, messageType string, message any) (any, error) {
	return a.requestWithin(ctx, messageType, message, actionAckDeadline)
}

func (a *ActionConnector) requestWithin(ctx context.Context, messageType string, message any, within time.Duration) (any, error) {
	data, err := actionrun.Encode(message)
	if err != nil {
		return nil, err
	}
	var header actionrun.Header
	encoded, _ := json.Marshal(message)
	_ = json.Unmarshal(encoded, &header)
	acks := make(chan any, 1)
	a.mu.Lock()
	conn := a.conn
	a.waiters[header.MessageID] = actionWaiter{ackType: messageType + "_ack", acks: acks}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.waiters, header.MessageID)
		a.mu.Unlock()
	}()
	if conn == nil {
		return nil, errors.New("action session is not connected")
	}
	deadline := time.NewTimer(within)
	defer deadline.Stop()
	resend := time.NewTicker(actionResendInterval)
	defer resend.Stop()
	for {
		if err := conn.Publish(a.subject("orch", messageType), data); err != nil {
			return nil, err
		}
		select {
		case value := <-acks:
			return value, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("%s %s not acknowledged", messageType, header.MessageID)
		case <-resend.C:
		}
	}
}

func header(messageType, messageID string) actionrun.Header {
	if messageID == "" {
		messageID = newMessageID()
	}
	return actionrun.Header{Type: messageType, SchemaVersion: actionrun.SchemaVersion, MessageID: messageID}
}

func newMessageID() string {
	value := make([]byte, 16)
	_, _ = rand.Read(value)
	return "msg_" + hex.EncodeToString(value)
}

func acceptedAck(messageType string, ackedMessageID string) actionrun.AckHeader {
	return actionrun.AckHeader{Type: messageType, SchemaVersion: actionrun.SchemaVersion, AckedMessageID: &ackedMessageID, Accepted: true}
}

func refusedAck(messageType string, ackedMessageID *string, code string) actionrun.AckHeader {
	return actionrun.AckHeader{Type: messageType, SchemaVersion: actionrun.SchemaVersion, AckedMessageID: ackedMessageID,
		Error: &actionrun.Failure{Code: code}}
}

func timestamp(value time.Time) string { return value.UTC().Format(time.RFC3339Nano) }

func clip(value string, maxRunes int) string {
	value = strings.ToValidUTF8(value, "?")
	if runes := []rune(value); len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return value
}

func (a *ActionConnector) handleCancel(ctx context.Context, cancel *actionrun.ActionCancel) actionrun.ActionCancelAck {
	ack := actionrun.ActionCancelAck{AckHeader: acceptedAck("action_cancel_ack", cancel.MessageID), RunID: &cancel.RunID,
		Attempts: []actionrun.CancelOutcome{}}

	seats := map[string]string{}
	if a.run != nil {
		seats = a.run.CancelAttempts(ctx, cancel.RunID, cancel.AttemptIDs, cancel.Reason)
	}
	for _, attemptID := range cancel.AttemptIDs {
		if outcome, ok := seats[attemptID]; ok {
			ack.Attempts = append(ack.Attempts, actionrun.CancelOutcome{AttemptID: attemptID, Outcome: outcome})
			continue
		}
		outcome := "not_found"
		ack.Attempts = append(ack.Attempts, actionrun.CancelOutcome{AttemptID: attemptID, Outcome: outcome})
	}
	return ack
}

func (a *ActionConnector) handleReconcile(ctx context.Context, reconcile *actionrun.ActionReconcile) {
	attempts := []actionrun.ReconcileAttempt{}
	if a.run != nil {
		attempts = append(attempts, a.run.ReconcileAttempts()...)
	}
	now := timestamp(time.Now())
	for page := int64(1); ; page++ {
		batch := attempts[:min(len(attempts), actionrun.MaxReconcilePageAttempts)]
		attempts = attempts[len(batch):]
		value, err := a.request(ctx, "action_reconcile_report", actionrun.ActionReconcileReport{
			Header: header("action_reconcile_report", ""), ReconcileMessageID: reconcile.MessageID, ReportedAt: now,
			Page: page, LastPage: len(attempts) == 0, Attempts: batch})
		if err != nil {
			log.Printf("send action reconcile report page %d: %v", page, err)
			return
		}
		if ack := value.(*actionrun.ActionReconcileReportAck); !ack.Accepted {
			log.Printf("action reconcile report page %d refused: %s", page, ack.Error.Code)
			return
		}
		if len(attempts) == 0 {
			return
		}
	}
}

func (a *ActionConnector) rejectOffer(ctx context.Context, offer *actionrun.ActionOffer) {
	ids := []string{}
	for _, execution := range offer.Executions {
		ids = append(ids, execution.AttemptID)
	}
	detail := "legacy action-run execution was removed; use distributed runs"
	_, err := a.request(ctx, "action_offer_rejected", actionrun.ActionOfferRejected{Header: header("action_offer_rejected", ""), RunID: offer.RunID, OfferID: offer.OfferID, AttemptIDs: ids, Reason: "policy_refused", Detail: &detail})
	if err != nil {
		log.Printf("reject legacy action offer: %v", err)
	}
}

func refuseStart(start *actionrun.ActionStart) actionrun.ActionStartAck {
	ack := actionrun.ActionStartAck{AckHeader: acceptedAck("action_start_ack", start.MessageID), RunID: &start.RunID, Attempts: []actionrun.StartAckAttempt{}}
	for _, execution := range start.Executions {
		ack.Attempts = append(ack.Attempts, actionrun.StartAckAttempt{AttemptID: execution.TaskID, Reason: "policy_refused"})
	}
	return ack
}
