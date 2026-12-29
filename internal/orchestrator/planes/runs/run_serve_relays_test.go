package runs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestHomeWorkerServesThroughARelayOnlyOnceItsBackLinkRuns(t *testing.T) {
	home := []string{runseat.Capability, runseat.ServeCapability, runseat.ServeRelayedCapability}
	public := []string{runseat.Capability, runseat.ServeCapability, runseat.RelayCapability, runseat.ServeRelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_b": home, "worker_a": public,
		"worker_old": {runseat.Capability, runseat.RelayCapability}})
	ctx := context.Background()
	serveFeature := func() bool {
		a := &ActionConnector{policy: ActionPolicy{Serve: true}, run: run}
		observation, _ := run.registry.Observation("worker_b")
		return a.policy.Serve && a.run.servesNow(observation.WorkerID, observation.Capabilities)
	}
	if serveFeature() {
		t.Fatal("a home Worker without a serve relay counts as a serve Worker")
	}

	run.ensureServeRelays(ctx)
	if len(transport.offered) != 1 || transport.workers[0] != "worker_a" {
		t.Fatalf("serve relays dispatched to %v (want worker_a: the one listing serve.relay)", transport.workers)
	}
	relaySpec := transport.offered[0]
	var relay runseat.Relay
	if err := json.Unmarshal(relaySpec.Payload, &relay); err != nil || relay.Serve == nil || len(relay.Agents) != 0 || relay.Validate(time.Now()) != nil {
		t.Fatalf("serve relay payload %+v (%v)", relay, err)
	}
	if relaySpec.Kind != domain.KindRunRelay || !slices.Contains(relaySpec.RequiredCapabilities, runseat.ServeRelayCapability) {
		t.Fatalf("serve relay workload %+v", relaySpec)
	}
	run.ensureServeRelays(ctx)
	if len(transport.offered) != 1 {
		t.Fatal("a second check dispatched a second serve relay")
	}
	if serveFeature() {
		t.Fatal("the home Worker counts before its back-link runs")
	}

	runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.7:7443", TLSCertificateSHA256: tlsLikeDigest("c"),
		ExpiresAt: relay.ExpiresAt.UTC().Format(time.RFC3339Nano)}
	encoded, _ := json.Marshal(runtime)
	progress := func() {
		t.Helper()
		if err := run.tasks.HandleProgress(relaySpec.Identity.WorkerID, domain.Progress{WorkloadID: relaySpec.WorkloadID, AttemptID: relaySpec.AttemptID,
			Outputs: map[string]string{runseat.RelayProgressRuntime: string(encoded)}}); err != nil {
			t.Fatal(err)
		}
	}
	progress()
	if len(transport.offered) != 2 || transport.workers[1] != "worker_b" {
		t.Fatalf("back-link dispatched to %v", transport.workers)
	}
	backSpec := transport.offered[1]
	var back runseat.ServeBack
	if err := json.Unmarshal(backSpec.Payload, &back); err != nil || back.Validate(time.Now()) != nil {
		t.Fatalf("back-link payload %+v (%v)", back, err)
	}
	if backSpec.Kind != domain.KindRunServeBack || back.RelayID != relay.RelayID || back.BaseURL != runtime.BaseURL ||
		back.CertSHA != runtime.TLSCertificateSHA256 || tlsDigestOf(back.Token) != relay.Serve.TicketSHA256 {
		t.Fatalf("back-link %+v for relay %+v", back, relay)
	}
	run.mu.Lock()
	run.relays = map[string]*runRelay{}
	run.mu.Unlock()
	run.adoptRelays()
	if len(run.relays) != 0 {
		t.Fatal("a serve relay was adopted as an agent relay")
	}
	progress()
	if len(transport.offered) != 2 {
		t.Fatal("the same endpoint dispatched a second back-link")
	}
	if serveFeature() {
		t.Fatal("the home Worker counts before the relay holds a back-connection")
	}
	if err := run.tasks.HandleProgress("worker_b", domain.Progress{WorkloadID: backSpec.WorkloadID, AttemptID: backSpec.AttemptID,
		Outputs: map[string]string{runseat.ServeBackProgressUp: "true"}}); err != nil {
		t.Fatal(err)
	}
	if !serveFeature() {
		t.Fatal("the home Worker does not count once its back-link runs")
	}

	run.stopOrphanServeRelays(ctx)
	if len(transport.cancelled) != 0 {
		t.Fatalf("a reconnection stopped %v", transport.cancelled)
	}

	if err := run.tasks.HandleResult(ctx, domain.Result{WorkloadID: relaySpec.WorkloadID, AttemptID: relaySpec.AttemptID, State: domain.StateFailed,
		CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if serveFeature() {
		t.Fatal("the home Worker still counts once its relay ended")
	}
	if !slices.Contains(transport.cancelled, backSpec.WorkloadID) {
		t.Fatalf("the back-link was not stopped: %v", transport.cancelled)
	}
	run.ensureServeRelays(ctx)
	if len(transport.offered) != 3 || transport.offered[2].Kind != domain.KindRunRelay {
		t.Fatalf("no new serve relay after the first ended: %d workloads", len(transport.offered))
	}

	run.mu.Lock()
	run.serveLinks = map[string]*serveLink{}
	run.mu.Unlock()
	run.stopOrphanServeRelays(ctx)
	if !slices.Contains(transport.cancelled, transport.offered[2].WorkloadID) {
		t.Fatalf("an untracked serve relay kept running: %v", transport.cancelled)
	}
}

func TestServeOfferSkipsAHomeWorkerWithoutItsBackLink(t *testing.T) {
	home := []string{runseat.Capability, runseat.ServeCapability, runseat.ServeRelayedCapability}
	run, _ := relayConnector(t, map[string][]string{"worker_b": home})
	offer := &runcontrol.SeatOffer{Serve: &runcontrol.SeatOfferServe{}, Seats: []runcontrol.OfferSeat{{SeatID: "seat_0"}}}
	run.mu.Lock()
	_, err := run.placeOfferPassLocked(offer, time.Now().Add(time.Minute), "", "", nil, false, "")
	run.mu.Unlock()
	if err == nil {
		t.Fatal("a serve seat was placed on a home Worker whose back-link is down")
	}
	run.mu.Lock()
	run.serveLinks["worker_b"] = &serveLink{homeID: "worker_b", up: true}
	_, err = run.placeOfferPassLocked(offer, time.Now().Add(time.Minute), "", "", nil, false, "")
	run.mu.Unlock()
	if err != nil {
		t.Fatalf("a home Worker whose back-link runs: %v", err)
	}
}

func TestHomeWorkerTakesInboundWorkspaceLegsThroughItsServeRelay(t *testing.T) {
	home := []string{runseat.Capability, runseat.WorkspaceCapability, runseat.ServeRelayedCapability}
	public := []string{runseat.Capability, runseat.WorkspaceCapability, runseat.RelayCapability, runseat.ServeRelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_b": home, "worker_a": public, "worker_c": {runseat.Capability}})
	leg := func(direction, peer string) workspaceLegDetails {
		return workspaceLegDetails{Direction: direction, Peer: workspaceLegPeer{Kind: peer}}
	}
	inbound := []workspaceLegDetails{leg(runseat.WorkspaceRead, runseat.WorkspacePeerWorkers), leg(runseat.WorkspaceRead, runseat.WorkspacePeerAgents),
		leg(runseat.WorkspaceWrite, runseat.WorkspacePeerAgent)}
	outbound := []workspaceLegDetails{leg(runseat.WorkspaceRead, runseat.WorkspacePeerStorage), leg(runseat.WorkspaceWrite, runseat.WorkspacePeerStorage),
		leg(runseat.WorkspaceWrite, runseat.WorkspacePeerWorker), leg(runseat.WorkspaceRead, runseat.WorkspacePeerReport)}
	for _, details := range outbound {
		if reason := run.workspaceWorkerRefusal("worker_b", details); reason != "" {
			t.Fatalf("a %s leg with peer %s on a home Worker without its relay: %s", details.Direction, details.Peer.Kind, reason)
		}
	}
	for _, details := range inbound {
		if reason := run.workspaceWorkerRefusal("worker_b", details); !strings.Contains(reason, "has no listener and its serve relay is not up") {
			t.Fatalf("a %s leg with peer %s on a home Worker without its relay: %q", details.Direction, details.Peer.Kind, reason)
		}
		if reason := run.workspaceWorkerRefusal("worker_a", details); reason != "" {
			t.Fatalf("a %s leg with peer %s on a public Worker: %s", details.Direction, details.Peer.Kind, reason)
		}
	}
	if reason := run.workspaceWorkerRefusal("worker_c", outbound[0]); !strings.Contains(reason, "serves no workspace legs (run.workspace)") {
		t.Fatalf("a Worker without run.workspace: %q", reason)
	}

	ctx := context.Background()
	run.ensureServeRelays(ctx)
	if len(transport.offered) != 1 || transport.workers[0] != "worker_a" {
		t.Fatalf("serve relays dispatched to %v (want one, on worker_a, for the home Worker's workspace legs)", transport.workers)
	}
	relaySpec := transport.offered[0]
	var relay runseat.Relay
	if err := json.Unmarshal(relaySpec.Payload, &relay); err != nil {
		t.Fatal(err)
	}
	runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.7:7443", TLSCertificateSHA256: tlsLikeDigest("c"),
		ExpiresAt: relay.ExpiresAt.UTC().Format(time.RFC3339Nano)}
	encoded, _ := json.Marshal(runtime)
	if err := run.tasks.HandleProgress(relaySpec.Identity.WorkerID, domain.Progress{WorkloadID: relaySpec.WorkloadID, AttemptID: relaySpec.AttemptID,
		Outputs: map[string]string{runseat.RelayProgressRuntime: string(encoded)}}); err != nil {
		t.Fatal(err)
	}
	if len(transport.offered) != 2 || transport.workers[1] != "worker_b" || transport.offered[1].Kind != domain.KindRunServeBack {
		t.Fatalf("back-link dispatched to %v", transport.workers)
	}
	backSpec := transport.offered[1]
	if err := run.tasks.HandleProgress("worker_b", domain.Progress{WorkloadID: backSpec.WorkloadID, AttemptID: backSpec.AttemptID,
		Outputs: map[string]string{runseat.ServeBackProgressUp: "true"}}); err != nil {
		t.Fatal(err)
	}
	for _, details := range inbound {
		if reason := run.workspaceWorkerRefusal("worker_b", details); reason != "" {
			t.Fatalf("a %s leg with peer %s on a home Worker whose back-link runs: %s", details.Direction, details.Peer.Kind, reason)
		}
	}
}

func tlsDigestOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

var _ = dispatch.SourceRun

func TestServeRelayRemountRenewalAndLoss(t *testing.T) {
	home := []string{runseat.Capability, runseat.ServeCapability, runseat.ServeRelayedCapability}
	public := []string{runseat.Capability, runseat.RelayCapability, runseat.ServeRelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_b": home, "worker_a": public, "worker_c": public})
	ctx := context.Background()
	runtimeOf := func(cert string) string {
		encoded, _ := json.Marshal(runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.7:7443",
			TLSCertificateSHA256: tlsLikeDigest(cert), ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)})
		return string(encoded)
	}
	progress := func(spec domain.Spec, outputs map[string]string) {
		t.Helper()
		if err := run.tasks.HandleProgress(spec.Identity.WorkerID, domain.Progress{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
			Outputs: outputs}); err != nil {
			t.Fatal(err)
		}
	}

	up := func(relaySpec domain.Spec) domain.Spec {
		t.Helper()
		before := len(transport.offered)
		progress(relaySpec, map[string]string{runseat.RelayProgressRuntime: runtimeOf("c")})
		if len(transport.offered) != before+1 || transport.offered[before].Kind != domain.KindRunServeBack {
			t.Fatalf("no back-link after the relay's endpoint: %d workloads", len(transport.offered))
		}
		backSpec := transport.offered[before]
		progress(backSpec, map[string]string{runseat.ServeBackProgressUp: "true"})
		return backSpec
	}
	run.ensureServeRelays(ctx)
	relaySpec := transport.offered[0]
	backSpec := up(relaySpec)
	if !run.serveRelayUp("worker_b") {
		t.Fatal("not up")
	}

	progress(relaySpec, map[string]string{runseat.RelayProgressRuntime: runtimeOf("c")})
	if len(transport.cancelled) != 0 || len(transport.offered) != 2 || !run.serveRelayUp("worker_b") {
		t.Fatalf("a same-certificate remount moved the back-link: cancelled %v, %d workloads", transport.cancelled, len(transport.offered))
	}

	progress(relaySpec, map[string]string{runseat.RelayProgressRuntime: runtimeOf("d")})
	if !slices.Contains(transport.cancelled, backSpec.WorkloadID) || len(transport.offered) != 3 ||
		transport.offered[2].WorkloadID == backSpec.WorkloadID || run.serveRelayUp("worker_b") {
		t.Fatalf("a new certificate: cancelled %v, workloads %d", transport.cancelled, len(transport.offered))
	}
	backSpec = transport.offered[2]
	progress(backSpec, map[string]string{runseat.ServeBackProgressUp: "true"})

	progress(backSpec, map[string]string{runseat.ServeBackProgressUp: "false"})
	if run.serveRelayUp("worker_b") {
		t.Fatal("a back-link reported down still counts")
	}
	progress(backSpec, map[string]string{runseat.ServeBackProgressUp: "true"})

	run.mu.Lock()
	old := run.serveLinks["worker_b"]
	old.expires = time.Now().Add(30 * time.Minute)
	run.mu.Unlock()
	run.ensureServeRelays(ctx)
	if len(transport.offered) != 4 || transport.workers[3] != transport.workers[0] {
		t.Fatalf("renewal relay on %v", transport.workers)
	}
	if !run.serveRelayUp("worker_b") || len(transport.cancelled) != 1 {
		t.Fatalf("the renewal stopped the old pair before it was up: cancelled %v", transport.cancelled)
	}
	run.ensureServeRelays(ctx)
	if len(transport.offered) != 4 {
		t.Fatal("a renewal in progress dispatched another")
	}
	renewal := transport.offered[3]
	up(renewal)
	if !slices.Contains(transport.cancelled, transport.offered[0].WorkloadID) || !slices.Contains(transport.cancelled, backSpec.WorkloadID) {
		t.Fatalf("the renewed pair kept running: cancelled %v", transport.cancelled)
	}
	run.mu.Lock()
	current := run.serveLinks["worker_b"]
	run.mu.Unlock()
	if current == old || current.previous != nil || !run.serveRelayUp("worker_b") {
		t.Fatal("the renewal did not take over")
	}

	stale := time.Now().Add(-2 * actionWorkerMaxAge)
	observation, _ := run.registry.Observation(current.relayWorker)
	observation.ObservedAt = stale
	if err := run.registry.UpdateObservation(observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	if observation, _ := run.registry.Observation(current.relayWorker); time.Since(observation.ObservedAt) <= actionWorkerMaxAge {
		t.Skip("the registry refreshes observation times")
	}
	run.ensureServeRelays(ctx)
	run.mu.Lock()
	replaced := run.serveLinks["worker_b"]
	run.mu.Unlock()
	if replaced == nil || replaced == current || replaced.relayWorker == current.relayWorker || run.serveRelayUp("worker_b") {
		t.Fatalf("a pair on a gone relay Worker: %+v", replaced)
	}
}

func TestServeRelayStuckPairsAndMissedProgress(t *testing.T) {
	home := []string{runseat.Capability, runseat.ServeCapability, runseat.ServeRelayedCapability}
	public := []string{runseat.Capability, runseat.RelayCapability, runseat.ServeRelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_b": home, "worker_a": public, "worker_c": public})
	ctx := context.Background()
	run.ensureServeRelays(ctx)
	if len(transport.workers) != 1 || transport.workers[0] != "worker_a" {
		t.Fatalf("first relay on %v", transport.workers)
	}

	run.mu.Lock()
	run.serveLinks["worker_b"].waiting = time.Now().Add(-serveRelayUpWait - time.Second)
	run.mu.Unlock()
	run.ensureServeRelays(ctx)
	if len(transport.workers) != 2 || transport.workers[1] != "worker_c" || !slices.Contains(transport.cancelled, transport.offered[0].WorkloadID) {
		t.Fatalf("a stuck pair: relays on %v, cancelled %v", transport.workers, transport.cancelled)
	}
	relaySpec := transport.offered[1]
	encoded, _ := json.Marshal(runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.9:7443",
		TLSCertificateSHA256: tlsLikeDigest("e"), ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)})
	if err := run.tasks.HandleProgress("worker_c", domain.Progress{WorkloadID: relaySpec.WorkloadID, AttemptID: relaySpec.AttemptID,
		Outputs: map[string]string{runseat.RelayProgressRuntime: string(encoded)}}); err != nil {
		t.Fatal(err)
	}
	backSpec := transport.offered[2]

	run.tasks.RegisterSink(dispatch.SourceRun, nil)
	if err := run.tasks.HandleProgress("worker_b", domain.Progress{WorkloadID: backSpec.WorkloadID, AttemptID: backSpec.AttemptID,
		Outputs: map[string]string{runseat.ServeBackProgressUp: "true"}}); err != nil {
		t.Fatal(err)
	}
	if run.serveRelayUp("worker_b") {
		t.Fatal("progress reached the connector without a sink")
	}
	run.ensureServeRelays(ctx)
	if !run.serveRelayUp("worker_b") {
		t.Fatal("the check did not take the back-link's saved state")
	}
	run.tasks.RegisterSink(dispatch.SourceRun, run)

	run.mu.Lock()
	old := run.serveLinks["worker_b"]
	old.expires = time.Now().Add(30 * time.Minute)
	run.mu.Unlock()
	run.ensureServeRelays(ctx)
	run.mu.Lock()
	renewal := run.serveLinks["worker_b"]
	renewal.waiting = time.Now().Add(-serveRelayUpWait - time.Second)
	run.mu.Unlock()
	if renewal == old || renewal.previous != old {
		t.Fatal("no renewal started")
	}
	run.ensureServeRelays(ctx)
	run.mu.Lock()
	current := run.serveLinks["worker_b"]
	run.mu.Unlock()
	if current != old || !run.serveRelayUp("worker_b") || !slices.Contains(transport.cancelled, "relay_"+renewal.relayID) {
		t.Fatalf("a stuck renewal: current %p (old %p), cancelled %v", current, old, transport.cancelled)
	}

	run.mu.Lock()
	old.expires = time.Now().Add(30 * time.Minute)
	run.mu.Unlock()
	run.ensureServeRelays(ctx)
	run.mu.Lock()
	renewal = run.serveLinks["worker_b"]
	run.mu.Unlock()
	if renewal == old {
		t.Fatal("no second renewal")
	}
	renewalSpec := transport.offered[len(transport.offered)-1]
	if err := run.tasks.HandleProgress(transport.workers[len(transport.workers)-1], domain.Progress{WorkloadID: renewalSpec.WorkloadID,
		AttemptID: renewalSpec.AttemptID, Outputs: map[string]string{runseat.RelayProgressRuntime: string(encoded)}}); err != nil {
		t.Fatal(err)
	}
	renewalBack := transport.offered[len(transport.offered)-1]
	if renewalBack.Kind != domain.KindRunServeBack {
		t.Fatalf("no back-link for the renewal: %s", renewalBack.Kind)
	}
	run.tasks.RegisterSink(dispatch.SourceRun, nil)
	if err := run.tasks.HandleProgress("worker_b", domain.Progress{WorkloadID: renewalBack.WorkloadID, AttemptID: renewalBack.AttemptID,
		Outputs: map[string]string{runseat.ServeBackProgressUp: "true"}}); err != nil {
		t.Fatal(err)
	}
	run.tasks.RegisterSink(dispatch.SourceRun, run)
	run.ensureServeRelays(ctx)
	run.mu.Lock()
	current = run.serveLinks["worker_b"]
	run.mu.Unlock()
	if current != renewal || current.previous != nil || !slices.Contains(transport.cancelled, transport.offered[1].WorkloadID) {
		t.Fatalf("a renewal up through its record kept the old pair: cancelled %v", transport.cancelled)
	}
}
