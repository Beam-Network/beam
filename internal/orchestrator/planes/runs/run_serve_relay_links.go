package runs

import (
	"context"
	"log"
	"strings"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (r *RunConnector) reconcileServeLinks(ctx context.Context) {
	type check struct {
		link     *serveLink
		relayKey string
		backKey  string
	}
	r.mu.Lock()
	checks := []check{}
	for _, link := range r.serveLinks {
		for candidate := link; candidate != nil; candidate = candidate.previous {
			checks = append(checks, check{candidate, candidate.relayKey, candidate.backKey})
		}
	}
	r.mu.Unlock()
	for _, item := range checks {
		for _, key := range []string{item.relayKey, item.backKey} {
			if record, found := r.tasks.Record(key); key != "" && found && recordEnded(record) {
				r.deliverServeRelayResult(ctx, record)
			}
		}
		if item.backKey == "" {
			continue
		}
		record, found := r.tasks.Record(item.backKey)
		if !found || record.Progress == nil {
			continue
		}
		if state, reported := record.Progress.Outputs[runseat.ServeBackProgressUp]; reported {
			var retired *serveLink
			r.mu.Lock()
			if item.link.backKey == item.backKey && (item.link.up != (state == "true") || (item.link.up && item.link.previous != nil)) {
				retired = r.setServeUpLocked(item.link, state == "true")
			}
			r.mu.Unlock()
			if retired != nil {
				r.stopServeLink(ctx, retired, "renewed by serve relay "+item.link.relayID)
			}
		}
	}
}

func (r *RunConnector) deliverServeRelayResult(ctx context.Context, record dispatch.Record) bool {
	if record.Spec.Kind != domain.KindRunServeBack {
		_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
		if record.Spec.Kind != domain.KindRunRelay || !strings.HasPrefix(relayID, "rlsv_") {
			return false
		}
	}
	r.mu.Lock()
	link := r.trackedServeLinkLocked(record.WorkloadKey)
	if link != nil {
		current := r.serveLinks[link.homeID]
		switch {
		case current == link && link.previous != nil:
			r.serveLinks[link.homeID] = link.previous
		case current == link:
			delete(r.serveLinks, link.homeID)
		default:
			current.previous = nil
		}
		link.previous = nil
	}
	r.mu.Unlock()
	if link != nil {
		r.stopServeLink(ctx, link, "its serve relay or back-link ended")
	}
	return true
}

func (r *RunConnector) dropServeLink(ctx context.Context, homeID, reason string) {
	r.mu.Lock()
	link := r.serveLinks[homeID]
	delete(r.serveLinks, homeID)
	r.mu.Unlock()
	for ; link != nil; link = link.previous {
		r.stopServeLink(ctx, link, reason)
	}
}

func (r *RunConnector) stopServeLink(ctx context.Context, link *serveLink, reason string) {
	for _, key := range []string{link.backKey, link.relayKey} {
		if record, found := r.tasks.Record(key); key != "" && found && !recordEnded(record) {
			r.stopRecord(ctx, record, reason)
		}
	}
	log.Printf("serve relay %s of Worker %s stopped: %s", link.relayID, link.homeID, reason)
}

func (r *RunConnector) stopOrphanServeRelays(ctx context.Context) {

	tracked := map[string]bool{}
	r.mu.Lock()
	for _, link := range r.serveLinks {
		for candidate := link; candidate != nil; candidate = candidate.previous {
			tracked[candidate.relayKey], tracked[candidate.backKey] = true, true
		}
	}
	r.mu.Unlock()
	for _, record := range r.tasks.Records() {
		if record.Source != dispatch.SourceRun || recordEnded(record) || tracked[record.WorkloadKey] {
			continue
		}
		_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
		if record.Spec.Kind == domain.KindRunServeBack || (record.Spec.Kind == domain.KindRunRelay && strings.HasPrefix(relayID, "rlsv_")) {
			r.stopRecord(ctx, record, "the orchestrator restarted: a new serve relay follows")
		}
	}
}
