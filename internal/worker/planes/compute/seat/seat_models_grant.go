package seat

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

var modelsGrantWait = 10 * time.Minute

func (s *seatHost) readsWithRunGrant() bool {
	return slices.ContainsFunc(s.seat.Slots, func(slot runseat.SlotAction) bool {
		for _, model := range slot.Models {
			if model.ReadsWithRunGrant() {
				return true
			}
		}
		return false
	})
}

func (s *seatHost) runGrant(ctx context.Context) (string, *seatFailure) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", failf("model_unavailable", true, "generate the run grant key: %v", err)
	}
	publicKey := runcontrol.RunGrantPublicKey(key)
	s.emit(ctx, runseat.Event{Kind: runseat.EventModelsGrant, ModelsGrant: &runseat.ModelsGrantRequest{PublicKey: publicKey}}, false)
	answer, failure := s.awaitModelsGrant(ctx, publicKey)
	if failure != nil {
		return "", failure
	}
	if refusal := answer.Refusal; refusal != nil {
		detail := ""
		if refusal.Detail != nil {
			detail = ": " + *refusal.Detail
		}
		return "", failf("model_unavailable", refusal.Code == runcontrol.AckGrantUnavailable, "the run grant was refused, %s%s", refusal.Code, detail)
	}
	grant, err := runcontrol.OpenRunGrant(answer.Sealed, key, runcontrol.RunGrantAttempt{RunID: s.seat.RunID, SeatID: s.seat.SeatID, AttemptID: s.seat.AttemptID})
	if err != nil {
		return "", failf("model_unavailable", false, "%v", err)
	}
	return grant, nil
}

func (s *seatHost) awaitModelsGrant(ctx context.Context, publicKey string) (runseat.ModelsGrantAnswer, *seatFailure) {
	deadline := time.NewTimer(modelsGrantWait)
	defer deadline.Stop()
	ticker := time.NewTicker(computehost.SeatInboxInterval)
	defer ticker.Stop()
	s.mu.Lock()
	next := s.state.Handled + 1
	s.mu.Unlock()
	for {
		for {
			encoded, err := os.ReadFile(filepath.Join(s.inbox, runseat.InboxMessageName(next)))
			if err != nil {
				break
			}
			next++
			var signal runseat.Signal
			if json.Unmarshal(encoded, &signal) != nil || signal.Message == nil {
				continue
			}
			switch message := signal.Message; {
			case message.Type == runseat.MessageModelsGrant && message.ModelsGrant != nil && message.ModelsGrant.PublicKey == publicKey:
				return *message.ModelsGrant, nil
			case message.Type == runseat.MessageSeatStop:
				return runseat.ModelsGrantAnswer{}, failf("model_unavailable", false, "the seat stopped before its run grant came")
			}
		}
		select {
		case <-ctx.Done():
			return runseat.ModelsGrantAnswer{}, failf("model_unavailable", true, "waiting for the run grant: %v", ctx.Err())
		case <-deadline.C:
			return runseat.ModelsGrantAnswer{}, failf("model_unavailable", true, "no run grant within %s", modelsGrantWait)
		case <-ticker.C:
		}
	}
}
