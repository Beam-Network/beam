package runs

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func grantWorker(status string, capabilities []string, observedAt, now time.Time) bool {
	return status == "active" && slices.Contains(capabilities, runseat.ServeCapability) &&
		slices.Contains(capabilities, runseat.ServeGrantCapability) && !observedAt.IsZero() && now.Sub(observedAt) <= actionWorkerMaxAge
}

func grantServe(serve *runcontrol.SeatOfferServe) bool {
	return serve != nil && serve.HubAccess == runcontrol.ServeHubAccessGrant
}

func modelsGrantWorker(status string, capabilities []string, observedAt, now time.Time) bool {
	return status == "active" && slices.Contains(capabilities, runseat.Capability) &&
		slices.Contains(capabilities, runseat.ModelsGrantCapability) && !observedAt.IsZero() && now.Sub(observedAt) <= actionWorkerMaxAge
}

func startReadsWithRunGrant(start *runcontrol.SeatStart) bool {
	if start == nil {
		return false
	}
	return slices.ContainsFunc(start.Slots, func(slot runcontrol.SeatSlot) bool {
		for _, model := range slot.Models {
			if model.ReadsWithRunGrant() {
				return true
			}
		}
		return false
	})
}

var (
	modelsGrantRetry = 15 * time.Second
	modelsGrantTries = 8
)

func (r *RunConnector) relayModelsGrant(runID, seatID, attemptID, publicKey string) {
	r.goSafe("models_grant", func() {
		answer := runseat.ModelsGrantAnswer{PublicKey: publicKey}
		for try := 1; ; try++ {
			r.mu.Lock()
			current, ok := r.seats[runSeatKey(runID, seatID)]
			live := ok && current.attemptID == attemptID && current.stopReason == "" && startReadsWithRunGrant(current.start)
			r.mu.Unlock()
			if !live {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), actionAckDeadline+5*time.Second)
			value, err := r.request(ctx, "models_grant", runcontrol.ModelsGrant{Header: runHeader("models_grant"),
				RunID: runID, SeatID: seatID, AttemptID: attemptID, PublicKey: publicKey})
			cancel()
			var refusal *runcontrol.Failure
			switch {
			case err != nil:
				detail := "AR did not answer"
				refusal = &runcontrol.Failure{Code: runcontrol.AckGrantUnavailable, Detail: &detail}
				log.Printf("run grant of %s/%s: %v", runID, seatID, err)
			case value.(*runcontrol.ModelsGrantAck).Accepted:
				grant := value.(*runcontrol.ModelsGrantAck).Grant
				answer.Sealed, answer.ExpiresAt = grant.Sealed, grant.ExpiresAt
			default:
				refusal = value.(*runcontrol.ModelsGrantAck).Error
			}
			if refusal != nil && refusal.Code == runcontrol.AckGrantUnavailable && try < modelsGrantTries {
				time.Sleep(modelsGrantRetry)
				continue
			}
			if refusal != nil {
				log.Printf("run grant of %s/%s refused: %s", runID, seatID, refusal.Code)
			}
			answer.Refusal = refusal
			r.forward(context.Background(), runID, seatID, runseat.Message{Type: runseat.MessageModelsGrant, ModelsGrant: &answer})
			return
		}
	})
}
