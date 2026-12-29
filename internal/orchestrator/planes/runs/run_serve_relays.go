package runs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var (
	serveRelayCheck = 10 * time.Second

	serveRelayLifetime = 24 * time.Hour
	serveRelayRenew    = time.Hour

	serveRelayUpWait = 2 * time.Minute

	serveRelayFailedFor = 10 * time.Minute

	serveBackRetry = 10 * time.Second
)

type serveLink struct {
	homeID      string
	relayWorker string
	relayID     string
	token       string
	relayKey    string
	backKey     string
	runtime     *runcontrol.SeatEndpoint

	up      bool
	waiting time.Time
	expires time.Time

	backTried time.Time

	previous *serveLink
}

func (r *RunConnector) serveRelayUp(workerID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.serveRelayUpLocked(workerID)
}

func (r *RunConnector) serveRelayUpLocked(workerID string) bool {
	link := r.serveLinks[workerID]
	return link != nil && (link.up || (link.previous != nil && link.previous.up))
}

func (r *RunConnector) servesNow(workerID string, capabilities []string) bool {
	return slices.Contains(capabilities, runseat.ServeCapability) && (!servesThroughRelay(capabilities) || r.serveRelayUp(workerID))
}

func servesThroughRelay(capabilities []string) bool {
	return slices.Contains(capabilities, runseat.ServeRelayedCapability)
}

func needsServeRelay(capabilities []string) bool {
	return servesThroughRelay(capabilities) &&
		(slices.Contains(capabilities, runseat.ServeCapability) || slices.Contains(capabilities, runseat.WorkspaceCapability))
}

func serveRelayHost(observation orchestrator.WorkerObservation, now time.Time) bool {
	return relayWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now) &&
		slices.Contains(observation.Capabilities, runseat.ServeRelayCapability)
}

func (r *RunConnector) runServeRelays(ctx context.Context) {
	ticker := time.NewTicker(serveRelayCheck)
	defer ticker.Stop()
	for {
		func() {
			defer r.contain("serve_relays")
			r.ensureServeRelays(ctx)
		}()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *RunConnector) ensureServeRelays(ctx context.Context) {
	now := time.Now()
	observations := r.registry.Observations()
	hosts := map[string]bool{}
	for _, observation := range observations {
		if serveRelayHost(observation, now) {
			hosts[observation.WorkerID] = true
		}
	}
	r.reconcileServeLinks(ctx)
	live := map[string]bool{}
	for _, observation := range observations {
		if observation.Status != "active" || now.Sub(observation.ObservedAt) > actionWorkerMaxAge ||
			!needsServeRelay(observation.Capabilities) {
			continue
		}
		homeID := observation.WorkerID
		live[homeID] = true
		r.mu.Lock()
		link := r.serveLinks[homeID]
		var lostPrevious *serveLink
		if link != nil && link.previous != nil && !hosts[link.previous.relayWorker] {
			lostPrevious, link.previous = link.previous, nil
		}
		lost := link != nil && !hosts[link.relayWorker]

		stuck := link != nil && !lost && !link.up && now.Sub(link.waiting) > serveRelayUpWait
		if lost || stuck {
			if r.serveRelayFailed[homeID] == nil {
				r.serveRelayFailed[homeID] = map[string]time.Time{}
			}
			r.serveRelayFailed[homeID][link.relayWorker] = now
		}
		var abandoned *serveLink
		if stuck && link.previous != nil {
			abandoned, r.serveLinks[homeID] = link, link.previous
			abandoned.previous, link = nil, link.previous
			stuck = false
		}
		renew := link != nil && !lost && !stuck && link.previous == nil && abandoned == nil && now.After(link.expires.Add(-serveRelayRenew))
		r.mu.Unlock()
		if lostPrevious != nil {
			r.stopServeLink(ctx, lostPrevious, "its relay Worker is gone")
		}
		if abandoned != nil {
			r.stopServeLink(ctx, abandoned, "the renewal did not come up")
		}
		switch {
		case lost:
			r.dropServeLink(ctx, homeID, "its relay Worker is gone")
			r.startServeRelay(ctx, homeID, "", nil, now)
		case stuck:
			r.dropServeLink(ctx, homeID, "it did not come up")
			r.startServeRelay(ctx, homeID, "", nil, now)
		case link == nil:
			r.startServeRelay(ctx, homeID, "", nil, now)
		case renew:

			r.startServeRelay(ctx, homeID, link.relayWorker, link, now)
		}
	}
	r.mu.Lock()
	gone := []string{}
	for workerID := range r.serveLinks {
		if !live[workerID] {
			gone = append(gone, workerID)
		}
	}
	r.mu.Unlock()
	for _, workerID := range gone {
		r.dropServeLink(ctx, workerID, "the Worker no longer serves through a relay")
	}
}

func (r *RunConnector) startServeRelay(ctx context.Context, homeID, prefer string, replacing *serveLink, now time.Time) {
	r.mu.Lock()
	hosted := map[string]int{}
	for _, link := range r.serveLinks {
		for candidate := link; candidate != nil; candidate = candidate.previous {
			hosted[candidate.relayWorker]++
		}
	}
	failed := map[string]bool{}
	for workerID, at := range r.serveRelayFailed[homeID] {
		if now.Sub(at) < serveRelayFailedFor {
			failed[workerID] = true
		} else {
			delete(r.serveRelayFailed[homeID], workerID)
		}
	}
	r.mu.Unlock()
	candidates := []string{}
	nodes := map[string]string{}
	for _, observation := range r.registry.Observations() {
		if observation.WorkerID != homeID && serveRelayHost(observation, now) && r.registry.Reservation(observation.WorkerID) == "" {
			candidates = append(candidates, observation.WorkerID)
			nodes[observation.WorkerID] = observation.NodeID
		}
	}
	if len(candidates) == 0 {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		if failed[candidates[i]] != failed[candidates[j]] {
			return !failed[candidates[i]]
		}
		if (candidates[i] == prefer) != (candidates[j] == prefer) {
			return candidates[i] == prefer
		}
		if hosted[candidates[i]] != hosted[candidates[j]] {
			return hosted[candidates[i]] < hosted[candidates[j]]
		}
		return candidates[i] < candidates[j]
	})
	relayWorkerID := candidates[0]
	token, suffix := randomToken(32), randomHex(12)
	if token == "" || suffix == "" {
		return
	}
	digest := sha256.Sum256([]byte(token))
	expires := now.Add(serveRelayLifetime)
	link := &serveLink{homeID: homeID, relayWorker: relayWorkerID, relayID: "rlsv_" + suffix, token: token, expires: expires, previous: replacing,
		waiting: now}
	runID := serveRelayRun(homeID)
	payload, _ := json.Marshal(runseat.Relay{RunID: runID, RelayID: link.relayID, ExpiresAt: expires,
		Serve: &runseat.ServeRelay{TicketSHA256: hex.EncodeToString(digest[:])}})
	spec := domain.Spec{
		WorkloadID: "relay_" + link.relayID, AttemptID: "a1", Kind: domain.KindRunRelay, Class: domain.ClassService,
		Source:               domain.Source{System: runseat.SourceSystem, Reference: runseat.RelayReference(runID, link.relayID)},
		RequiredCapabilities: []string{runseat.RelayCapability, runseat.ServeRelayCapability},
		Lease:                domain.Lease{OfferExpiresAt: now.Add(30 * time.Second), AssignmentExpiresAt: expires},
		Security:             domain.SecurityPolicy{TrustProfile: "run-engine-relay"},
		Payload:              payload,
	}
	link.relayKey = spec.Key()
	r.mu.Lock()
	if r.serveLinks[homeID] != replacing {
		r.mu.Unlock()
		return
	}
	r.serveLinks[homeID] = link
	r.mu.Unlock()
	if _, err := r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.Key(), Spec: spec,
		WorkerID: relayWorkerID, NodeID: nodes[relayWorkerID]}); err != nil {
		log.Printf("serve relay for Worker %s on Worker %s: %v", homeID, relayWorkerID, err)
		r.mu.Lock()
		if r.serveLinks[homeID] == link {
			if replacing != nil {
				r.serveLinks[homeID] = replacing
			} else {
				delete(r.serveLinks, homeID)
			}
		}
		r.mu.Unlock()
		return
	}
	log.Printf("serve relay %s for Worker %s dispatched to Worker %s", link.relayID, homeID, relayWorkerID)
}

func randomToken(size int) string {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func randomHex(size int) string {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	return hex.EncodeToString(raw)
}

func serveRelayRun(homeID string) string {
	sum := sha256.Sum256([]byte(homeID))
	return "serve_" + hex.EncodeToString(sum[:8])
}

func (r *RunConnector) trackedServeLinkLocked(key string) *serveLink {
	for _, link := range r.serveLinks {
		for candidate := link; candidate != nil; candidate = candidate.previous {
			if candidate.relayKey == key || (candidate.backKey != "" && candidate.backKey == key) {
				return candidate
			}
		}
	}
	return nil
}

func (r *RunConnector) deliverServeRelayProgress(ctx context.Context, record dispatch.Record, progress domain.Progress) bool {
	_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
	if !strings.HasPrefix(relayID, "rlsv_") {
		return false
	}
	encoded := progress.Outputs[runseat.RelayProgressRuntime]
	var runtime runcontrol.SeatEndpoint
	if encoded == "" || json.Unmarshal([]byte(encoded), &runtime) != nil || runtime.Protocol != runcontrol.RunRelaysProtocol ||
		len(runtime.TLSCertificateSHA256) != 64 || runtime.BaseURL == "" {
		return true
	}
	r.mu.Lock()
	link := r.trackedServeLinkLocked(record.WorkloadKey)
	sameEndpoint := link != nil && link.runtime != nil && link.runtime.BaseURL == runtime.BaseURL &&
		link.runtime.TLSCertificateSHA256 == runtime.TLSCertificateSHA256
	if link == nil || link.relayKey != record.WorkloadKey || (sameEndpoint && link.backKey != "") ||
		(sameEndpoint && time.Since(link.backTried) < serveBackRetry) {
		r.mu.Unlock()
		return true
	}
	link.backTried = time.Now()

	oldBack := link.backKey
	if link.up {
		link.waiting = time.Now()
	}
	link.backKey, link.up = "", false
	latest := runtime
	link.runtime = &latest
	homeID, back := link.homeID, runseat.ServeBack{RelayID: link.relayID, BaseURL: runtime.BaseURL, CertSHA: runtime.TLSCertificateSHA256,
		Token: link.token, ExpiresAt: link.expires}
	r.mu.Unlock()
	if oldBack != "" {
		if backRecord, found := r.tasks.Record(oldBack); found && !recordEnded(backRecord) {
			r.stopRecord(ctx, backRecord, "the serve relay remounted")
		}
	}
	observation, ok := r.registry.Observation(homeID)
	suffix := randomHex(6)
	if !ok || suffix == "" {
		return true
	}
	payload, _ := json.Marshal(back)
	spec := domain.Spec{
		WorkloadID: "serveback_" + link.relayID + "_" + suffix, AttemptID: "a1",
		Kind: domain.KindRunServeBack, Class: domain.ClassService,
		Source:               domain.Source{System: runseat.SourceSystem, Reference: serveRelayRun(homeID) + "/" + link.relayID},
		RequiredCapabilities: []string{runseat.ServeRelayedCapability},
		Lease:                domain.Lease{OfferExpiresAt: time.Now().Add(30 * time.Second), AssignmentExpiresAt: link.expires},
		Security:             domain.SecurityPolicy{TrustProfile: "run-engine-relay"},
		Payload:              payload,
	}
	record, err := r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.Key(), Spec: spec,
		WorkerID: homeID, NodeID: observation.NodeID})
	if err != nil {
		log.Printf("serve back-link of Worker %s to relay %s: %v", homeID, link.relayID, err)
		return true
	}
	r.mu.Lock()
	tracked := r.trackedServeLinkLocked(link.relayKey) == link && link.backKey == ""
	if tracked {
		link.backKey = spec.Key()
	}
	r.mu.Unlock()
	if !tracked {

		r.stopRecord(ctx, record, "its serve relay was dropped")
		return true
	}
	log.Printf("serve back-link of Worker %s to relay %s at %s dispatched", homeID, link.relayID, runtime.BaseURL)
	return true
}

func (r *RunConnector) deliverServeBackProgress(ctx context.Context, record dispatch.Record, progress domain.Progress) {
	state, reported := progress.Outputs[runseat.ServeBackProgressUp]
	if !reported {
		return
	}
	r.mu.Lock()
	link := r.trackedServeLinkLocked(record.WorkloadKey)
	if link == nil || link.backKey != record.WorkloadKey {
		r.mu.Unlock()
		return
	}
	retired := r.setServeUpLocked(link, state == "true")
	up := link.up
	r.mu.Unlock()
	log.Printf("Worker %s serves through relay %s: up %t", link.homeID, link.relayID, up)
	if retired != nil {
		r.stopServeLink(ctx, retired, "renewed by serve relay "+link.relayID)
	}
}

func (r *RunConnector) setServeUpLocked(link *serveLink, up bool) *serveLink {
	if link.up && !up {
		link.waiting = time.Now()
	}
	link.up = up
	var retired *serveLink
	if current := r.serveLinks[link.homeID]; current == link && up && link.previous != nil {
		retired, link.previous = link.previous, nil
	}
	return retired
}
