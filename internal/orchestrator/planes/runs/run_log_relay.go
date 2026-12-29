package runs

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func (r *RunConnector) runRelay(ctx context.Context) {
	ticker := time.NewTicker(runRelayInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		r.relayTick(ctx)
	}
}

func (r *RunConnector) relayTick(ctx context.Context) {
	defer r.contain("relay")
	r.mu.Lock()
	runs := make([]string, 0, len(r.outbox))
	for runID, entries := range r.outbox {
		if len(entries) > 0 {
			runs = append(runs, runID)
		}
	}
	r.mu.Unlock()
	slices.Sort(runs)
	r.flushBatches(ctx)

	r.persist()
	r.acknowledgeWritten(ctx)
	for _, runID := range runs {
		r.relay(ctx, runID)
	}
	r.relayReceipts(ctx)
}

func (r *RunConnector) flushBatches(ctx context.Context) {
	if !r.flushing.CompareAndSwap(false, true) {
		return
	}
	defer r.flushing.Store(false)
	r.flushReports()
	r.flushStreamReceipts(ctx)
}

func (r *RunConnector) acknowledgeWritten(ctx context.Context) {
	if !r.writesAhead() {
		return
	}
	type pending struct{ runID, seatID string }
	var due []pending
	r.mu.Lock()
	for _, seat := range r.seats {
		if seat.start != nil && r.ackThroughLocked(seat) > seat.acked {
			due = append(due, pending{seat.runID, seat.seatID})
		}
	}
	r.mu.Unlock()
	for _, seat := range due {
		r.acknowledge(ctx, seat.runID, seat.seatID, false)
	}
}

func (r *RunConnector) relay(ctx context.Context, runID string) {
	now := time.Now()
	writeAhead := r.writesAhead()
	r.mu.Lock()
	var batch []*runEntry
	size := 0
	kept := r.outbox[runID][:0]
	for _, entry := range r.outbox[runID] {
		if now.After(entry.notAfter) {
			log.Printf("drop %s of run %s: not relayed within %s", entry.kind, runID, runEntryRetention)
			continue
		}
		kept = append(kept, entry)
		entrySize := len(entry.item.BodyBase64) + len(entry.item.Signature) + len(entry.item.BodyHash) + 64
		if entry.stale || now.Before(entry.retryAt) || len(batch) == runcontrol.MaxAppendRecords || size+entrySize > runRelayBudget ||
			(len(batch) > 0 && (entry.solo || batch[0].solo)) || (writeAhead && !entry.persisted) {
			continue
		}
		batch = append(batch, entry)
		size += entrySize
	}
	r.outbox[runID] = kept
	r.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	items := make([]runcontrol.AppendItem, 0, len(batch))
	for _, entry := range batch {
		items = append(items, entry.item)
	}
	value, err := r.request(ctx, "log_relay", runcontrol.LogRelay{Header: runHeader("log_relay"), RunID: runID, Entries: items})
	if err != nil {
		log.Printf("relay %d entries of run %s: %v", len(batch), runID, err)
		r.retryLater(batch, 5*time.Second)
		return
	}
	ack := value.(*runcontrol.LogRelayAck)
	if !ack.Accepted {
		log.Printf("log relay of run %s refused: %s", runID, ack.Error.Code)
		switch ack.Error.Code {
		case "seat_unknown":
			if len(batch) == 1 {
				r.settle(runID, batch)
				return
			}
			r.mu.Lock()
			for _, entry := range batch {
				entry.solo = true
			}
			r.mu.Unlock()
		case "run_not_found", "run_terminal", "invalid_payload":
			r.settle(runID, batch)
		case "key_unknown":
			r.goSafe("run_keys", func() { _ = r.registerKey(ctx) })
			r.retryLater(batch, 5*time.Second)
		case "stale_epoch":
			r.markStale(runID, batch)
		default:
			r.retryLater(batch, 5*time.Second)
		}
		return
	}
	results := map[string]runcontrol.RelayResult{}
	for _, result := range ack.Results {
		results[result.BodyHash] = result
	}
	var done, retry, stale []*runEntry
	for _, entry := range batch {
		result, answered := results[entry.item.BodyHash]
		switch {
		case !answered:
			retry = append(retry, entry)
		case result.Appended:
			done = append(done, entry)
		case result.Code == "stale_epoch":
			stale = append(stale, entry)
		case result.Code == "key_unknown" || result.Code == "rate_limited":
			if result.Code == "key_unknown" {
				r.goSafe("run_keys", func() { _ = r.registerKey(ctx) })
			}
			retry = append(retry, entry)
		default:
			log.Printf("drop %s of run %s: refused %s: %v", entry.kind, runID, result.Code, deref(result.Detail))
			done = append(done, entry)
		}
	}
	r.settle(runID, done)
	r.retryLater(retry, 10*time.Second)
	if len(stale) > 0 {
		r.markStale(runID, stale)
	}
}

func (r *RunConnector) settle(runID string, entries []*runEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outbox[runID] = slices.DeleteFunc(r.outbox[runID], func(entry *runEntry) bool { return slices.Contains(entries, entry) })
	if len(r.outbox[runID]) == 0 {
		delete(r.outbox, runID)
	}
}

func (r *RunConnector) retryLater(entries []*runEntry, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range entries {
		entry.retryAt = time.Now().Add(delay)
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
