package seat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type SignalHandler struct {
	scratchRoot string
}

func NewSignalHandler(scratchRoot string) *SignalHandler {
	return &SignalHandler{scratchRoot: scratchRoot}
}

func (h *SignalHandler) Kind() domain.Kind { return domain.KindRunSignal }

func (h *SignalHandler) Validate(spec domain.Spec) error {
	_, err := decodeSignal(spec)
	return err
}

func decodeSignal(spec domain.Spec) (runseat.Signal, error) {
	var signal runseat.Signal
	if err := json.Unmarshal(spec.Payload, &signal); err != nil {
		return signal, fmt.Errorf("decode run signal: %w", err)
	}
	if !seatNamePattern.MatchString(signal.AttemptID) || signal.Sequence < 0 || signal.AckThrough < 0 {
		return signal, errors.New("run signal requires a valid attempt id, sequence and ack")
	}
	if (signal.Sequence > 0) != (signal.Message != nil) {
		return signal, errors.New("a run signal carries a message exactly when it has a sequence")
	}
	return signal, nil
}

func (h *SignalHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	signal, err := decodeSignal(spec)
	if err != nil {
		return domain.Result{}, err
	}
	if info, err := os.Stat(runseat.SeatDirectory(h.scratchRoot, signal.AttemptID)); err != nil || !info.IsDir() {
		return domain.Result{}, fmt.Errorf("run seat attempt %s is not on this Worker", signal.AttemptID)
	}
	inbox := runseat.InboxDirectory(h.scratchRoot, signal.AttemptID)
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		return domain.Result{}, err
	}
	if signal.Sequence > 0 && signal.Sequence > handledSignals(h.scratchRoot, signal.AttemptID) {
		if err := computehost.WriteAtomicJSON(filepath.Join(inbox, runseat.InboxMessageName(signal.Sequence)), signal); err != nil {
			return domain.Result{}, err
		}
	}
	if signal.AckThrough > 0 {
		if err := raiseSeatAck(inbox, signal.AckThrough); err != nil {
			return domain.Result{}, err
		}
	}
	return domain.Result{Outputs: map[string]string{"sequence": strconv.FormatInt(signal.Sequence, 10)}}, nil
}

func handledSignals(scratchRoot, attemptID string) int64 {
	encoded, err := os.ReadFile(filepath.Join(runseat.SeatDirectory(scratchRoot, attemptID), "host.json"))
	if err != nil {
		return 0
	}
	var state seatState
	_ = json.Unmarshal(encoded, &state)
	return state.Handled
}

func raiseSeatAck(inbox string, through int64) error {
	lock := filepath.Join(inbox, "ack.lock")
	deadline := time.Now().Add(5 * time.Second)
	for {
		file, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}

		if info, statErr := os.Stat(lock); statErr == nil && time.Since(info.ModTime()) > 10*time.Second {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			return errors.New("run seat ack is locked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer os.Remove(lock)
	if readSeatAck(inbox) >= through {
		return nil
	}
	return computehost.WriteAtomicJSON(filepath.Join(inbox, runseat.InboxAckName), through)
}
