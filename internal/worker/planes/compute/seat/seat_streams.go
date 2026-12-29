package seat

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	laneWatchInterval = time.Second
	laneDetachTimeout = 10 * time.Second
)

const streamsFile = "seat_streams.json"

func lanesSeat(seat runseat.Seat) bool {
	return seat.Session != nil && slices.Contains(seat.Session.Features, runcontrol.FeatureSeatSocket)
}

func (h *SeatHandler) validateLanes(seat runseat.Seat) error {
	if !lanesSeat(seat) {
		if seat.Streams != nil {
			return errors.New("only a session seat with the seat-socket feature carries streams")
		}
		return nil
	}
	if h.lanes == nil || h.lanes() == nil {
		return fmt.Errorf("%s this Worker serves no seat sockets", runseat.PolicyRefused)
	}
	for _, slot := range seat.Slots {
		if slot.Sandbox.Runtime != computehost.SandboxOCI {
			return fmt.Errorf("%s a seat socket needs an OCI session program", runseat.PolicyRefused)
		}
	}
	if seat.Streams == nil {
		return errors.New("a seat with the seat-socket feature carries its streams")
	}
	return seat.Streams.Validate()
}

type laneSeat struct {
	seat *seatHost
	host lanes.LaneHost
	ref  runseat.LaneSeat

	fail func(ctx context.Context, failure *seatFailure)

	lastRoundStep string

	byPeriod bool

	done chan struct{}

	mu    sync.Mutex
	round int64

	ended bool

	runtime  *runcontrol.SeatEndpoint
	renewing bool
	finished bool
}

func (h *seatHost) attachLanes(ctx context.Context, fail func(context.Context, *seatFailure)) (lanes *laneSeat, applied bool, failure *seatFailure) {
	if h.lanes == nil || h.seat.Streams == nil {
		return nil, false, failf("sandbox_failed", false, "this Worker serves no seat socket")
	}
	lanes = &laneSeat{seat: h, host: h.lanes, fail: fail, done: make(chan struct{}),
		ref: runseat.LaneSeat{RunID: h.seat.RunID, SeatID: h.seat.SeatID, AttemptID: h.seat.AttemptID}}
	for _, step := range h.seat.Session.Steps {
		if step.Phase == "round" {
			lanes.lastRoundStep = step.StepID
		}
	}
	if err := h.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: h.seat.RunID, SeatID: h.seat.SeatID,
		AttemptID: h.seat.AttemptID, Workspace: h.workspace, Streams: *h.seat.Streams}); err != nil {
		return nil, false, failf("sandbox_failed", true, "serve the seat socket: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(h.directory, streamsFile)); err == nil {
		var kept runseat.LaneStreams
		if json.Unmarshal(data, &kept) == nil {
			if err := h.lanes.ApplyLanes(ctx, kept); err != nil {
				log.Printf("run seat %s: kept seat_streams not applied: %v", h.seat.SeatID, err)
			} else if unavailable := lanes.mount(ctx); unavailable != "" {
				lanes.finish(ctx)
				return nil, false, failf("placement_failed", false, "the worker-tls carrier is unavailable: %s", unavailable)
			} else {
				applied = true
			}
		}
	}
	return lanes, applied, nil
}

func (l *laneSeat) apply(ctx context.Context, message runseat.Message) bool {
	seat := l.seat.seat
	if message.SeatStreams == nil {
		log.Printf("run seat %s: seat_streams without its message; ignored", seat.SeatID)
		return false
	}
	request := runseat.LaneStreams{RunID: seat.RunID, SeatID: seat.SeatID, AttemptID: seat.AttemptID,
		Streams: *message.SeatStreams, Peers: message.LanePeers, Circuit: message.Circuit}
	if err := l.host.ApplyLanes(ctx, request); err != nil {
		log.Printf("run seat %s: seat_streams of epoch %d refused: %v", seat.SeatID, message.SeatStreams.Epoch, err)
		return false
	}
	if err := computehost.WriteAtomicJSON(filepath.Join(l.seat.directory, streamsFile), request); err != nil {
		log.Printf("run seat %s: seat_streams not kept: %v", seat.SeatID, err)
	}
	if unavailable := l.mount(ctx); unavailable != "" {
		l.fail(ctx, failf("placement_failed", false, "the worker-tls carrier is unavailable: %s", unavailable))
		return false
	}
	return true
}

func (l *laneSeat) mount(ctx context.Context) string {
	mounted, err := l.host.MountLanes(ctx, l.ref)
	if err != nil {
		log.Printf("run seat %s: mount the run's worker-tls endpoint: %v", l.ref.SeatID, err)
		return ""
	}
	if mounted.Unavailable != "" || mounted.Runtime == nil {
		return mounted.Unavailable
	}
	l.mu.Lock()
	changed := l.runtime == nil || *l.runtime != *mounted.Runtime
	l.runtime = mounted.Runtime
	renew := !l.renewing && !l.finished
	l.renewing = l.renewing || renew
	l.mu.Unlock()
	if changed {
		l.seat.emit(ctx, runseat.Event{Kind: runseat.EventRuntime, Runtime: mounted.Runtime}, false)
	}
	if renew {
		go l.renew()
	}
	return ""
}

func (l *laneSeat) renew() {
	for {
		l.mu.Lock()
		expiresAt, _ := time.Parse(time.RFC3339Nano, l.runtime.ExpiresAt)
		l.mu.Unlock()
		wait := max(time.Until(expiresAt.Add(-lanes.LaneMountMargin)), time.Minute)
		select {
		case <-l.done:
			return
		case <-time.After(wait):
		}
		ctx, cancel := context.WithTimeout(context.Background(), laneDetachTimeout)
		l.mount(ctx)
		cancel()
	}
}

func (l *laneSeat) enterRound(ctx context.Context, round int64) {
	l.mu.Lock()
	previous := l.round
	if round > previous {
		l.round = round
	}
	l.mu.Unlock()
	if round > previous && previous > 0 {
		l.report(ctx, previous, false)
	}
}

func (l *laneSeat) roundDone(ctx context.Context, step runcontrol.StepRef) {
	if step.Phase != "round" || step.StepID != l.lastRoundStep {
		return
	}
	l.report(ctx, step.Round, true)
}

func (l *laneSeat) report(ctx context.Context, round int64, flush bool) {
	if l.byPeriod && !flush {
		return
	}
	ref := l.ref
	ref.Flush = flush
	state, err := l.host.LaneState(ctx, ref)
	if err != nil {
		log.Printf("run seat %s: stream receipts of round %d: %v", ref.SeatID, round, err)
		return
	}
	if l.byPeriod {
		l.mu.Lock()
		l.ended = true
		l.mu.Unlock()
	}
	l.emit(ctx, round, state.Receipts)
}

func (l *laneSeat) end(ctx context.Context) {
	l.mu.Lock()
	round := l.round
	l.mu.Unlock()
	l.report(ctx, round, true)
}

func (l *laneSeat) emit(ctx context.Context, round int64, receipts []runseat.BookedReceipt) {
	if l.byPeriod {
		for _, group := range receiptPeriods(receipts) {
			l.emitSpan(ctx, runseat.StreamReceiptsEvent{Period: group.period}, group.receipts)
		}
		return
	}
	l.emitSpan(ctx, runseat.StreamReceiptsEvent{Round: max(round, 1)}, receipts)
}

type periodGroup struct {
	period   uint64
	receipts []runseat.BookedReceipt
}

func receiptPeriods(receipts []runseat.BookedReceipt) []periodGroup {
	byPeriod := map[uint64][]runseat.BookedReceipt{}
	for _, booked := range receipts {
		byPeriod[booked.Receipt.Period] = append(byPeriod[booked.Receipt.Period], booked)
	}
	groups := make([]periodGroup, 0, len(byPeriod))
	for period, receipts := range byPeriod {
		groups = append(groups, periodGroup{period: period, receipts: receipts})
	}
	slices.SortFunc(groups, func(a, b periodGroup) int { return cmp.Compare(a.period, b.period) })
	return groups
}

func (l *laneSeat) emitSpan(ctx context.Context, span runseat.StreamReceiptsEvent, receipts []runseat.BookedReceipt) {
	for start := 0; start < len(receipts); start += runseat.MaxReceiptsByStreamEvent {
		event := span
		event.Receipts = receipts[start:min(start+runseat.MaxReceiptsByStreamEvent, len(receipts))]
		l.seat.emit(ctx, runseat.Event{Kind: runseat.EventStreamReceipts, StreamReceipts: &event}, false)
	}
}

func (l *laneSeat) periods(ctx context.Context) {
	for {
		now := time.Now()
		boundary := time.Unix(int64(runstream.ReceiptPeriod(now))+runstream.PeriodSeconds, 0)
		timer := time.NewTimer(boundary.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-l.done:
			timer.Stop()
			return
		case <-timer.C:
		}
		l.reportPeriod(ctx, runstream.ReceiptPeriod(boundary)-2*runstream.PeriodSeconds)
	}
}

func (l *laneSeat) reportPeriod(ctx context.Context, through uint64) {
	ref := l.ref
	ref.ThroughPeriod = through
	state, err := l.host.LaneState(ctx, ref)
	if err != nil {
		log.Printf("run seat %s: stream receipts of period %s: %v", ref.SeatID, runstream.PeriodOf(through).StartedAt, err)
		return
	}
	l.emit(ctx, 0, state.Receipts)
}

func (l *laneSeat) finish(ctx context.Context) {
	l.mu.Lock()
	if !l.finished {
		l.finished = true
		close(l.done)
	}
	l.mu.Unlock()
	detach, cancel := context.WithTimeout(context.Background(), laneDetachTimeout)
	defer cancel()
	state, err := l.host.DetachLanes(detach, l.ref)
	if err != nil {
		log.Printf("run seat %s: stop the seat socket: %v", l.ref.SeatID, err)
		return
	}
	l.mu.Lock()
	round := l.round
	l.mu.Unlock()
	l.emit(ctx, round, state.Receipts)
}

func (l *laneSeat) watch(ctx context.Context) {
	ticker := time.NewTicker(laneWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		ref := l.ref
		l.mu.Lock()
		if l.ended {

			ref.ThroughPeriod = math.MaxUint64
		}
		l.mu.Unlock()
		state, err := l.host.LaneState(ctx, ref)
		if err != nil {
			continue
		}
		l.emit(ctx, 0, state.Receipts)
		if state.Breach == "" {
			continue
		}
		l.fail(ctx, failf("program_protocol_error", false, "seat socket: %s", state.Breach))
		return
	}
}

func (s *seatHost) holdArtifact(hold runseat.HoldArtifact) error {
	digest, err := computehost.NormalizedSHA256(hold.SHA256)
	if err != nil {
		return err
	}
	data, err := base64.StdEncoding.DecodeString(hold.Data)
	if err != nil || len(data) > runseat.MaxHeldBatchBytes {
		return errors.New("the artifact is not base64 within its bound")
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != digest {
		return errors.New("the artifact does not match its digest")
	}
	if _, err := os.Stat(filepath.Join(s.artifacts, digest)); err == nil {
		return nil
	}
	if _, failure := s.receive(bytes.NewReader(data), digest, int64(len(data))); failure != nil {
		return failure
	}
	return nil
}
