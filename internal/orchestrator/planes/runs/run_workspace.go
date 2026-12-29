package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func checkWorkspaceOffer(offer workspaceLegOffer, now time.Time) error {
	details := offer.Details
	source := offer.PathAuthorizations.Source
	switch {
	case offer.Type != contracts.RoomWorkloadOffer || offer.SchemaVersion != contracts.RoomWorkloadSchema || offer.Kind != WorkspaceLegKind:
		return errors.New("not an action.workspace room workload offer")
	case offer.WorkloadID == "" || offer.RoomID == "" || !runseat.ValidWorkspaceToken(details.RunID) ||
		!runseat.ValidWorkspaceToken(details.TransferID) || strings.TrimSpace(details.Hotkey) == "":
		return errors.New("the offer names no leg, room, run, transfer or orchestrator")
	case offer.ChannelID != details.RunID || offer.UnitID != details.Hotkey || offer.SourceMemberID != details.Hotkey:
		return errors.New("channel_id is the run, unit_id and source_member_id the orchestrator's hotkey")
	case !strings.HasPrefix(offer.WorkloadID, details.TransferID+"."):
		return errors.New("a leg's workload id is <transfer_id>.<leg>")
	case offer.Epoch != 0 || offer.AuthorizationEpoch != 0 || offer.PlanEpoch != 0 || offer.DestinationSnapshot.SnapshotVersion != 0 || offer.Attempt == 0:
		return errors.New("a workspace leg's epochs are 0")
	case len(offer.DestinationSnapshot.Targets) != 0 || len(offer.PathAuthorizations.Targets) != 0:
		return errors.New("a workspace leg names its seats in details, no targets")
	case source.PathID != offer.WorkloadID || source.Role != "source" || source.Protocol != runseat.WorkspaceProtocol ||
		source.CoordinatorSignature == "" || !now.Before(source.ExpiresAt):
		return errors.New("the source path authorization does not authorize this leg")
	case offer.RequiredCapacity.Capability != runseat.WorkspaceKind || offer.RequiredCapacity.Units != int64(len(details.Seats)):
		return errors.New("the required capacity is action.workspace for every seat")
	case !now.Before(offer.OfferExpiresAt) || !now.Before(details.ExpiresAt):
		return errors.New("the offer or the leg has expired")
	case details.Direction != runseat.WorkspaceRead && details.Direction != runseat.WorkspaceWrite:
		return errors.New("a leg reads or writes")
	case len(details.Seats) == 0 || len(details.Seats) > workspaceLegMaxSeats:
		return fmt.Errorf("a leg lists 1 to %d seats", workspaceLegMaxSeats)
	case (details.Artifact == nil) == (details.Output == nil):
		return errors.New("a leg names exactly one of artifact and output")
	}
	read := details.Direction == runseat.WorkspaceRead
	switch details.Peer.Kind {
	case runseat.WorkspacePeerWorkers, runseat.WorkspacePeerReport, runseat.WorkspacePeerAgents:
		if !read {
			return errors.New("a write leg has no " + details.Peer.Kind + " peer")
		}
	case runseat.WorkspacePeerWorker, runseat.WorkspacePeerAgent:
		if read {
			return errors.New("a read leg has no " + details.Peer.Kind + " peer")
		}
	case runseat.WorkspacePeerStorage:
		if details.Artifact == nil {
			return errors.New("a storage leg names its artifact")
		}
	default:
		return errors.New("unknown workspace peer " + details.Peer.Kind)
	}
	if read && (len(details.Seats) != 1 || details.Seats[0].Path != nil) {
		return errors.New("a read leg reads one seat's artifacts/<sha256>")
	}
	if details.Artifact == nil && (!read || details.Peer.Kind == runseat.WorkspacePeerAgents) {
		return errors.New("only a read leg serving Workers or reporting may wait for a delivery's output")
	}
	if artifact := details.Artifact; artifact != nil && (artifact.SizeBytes <= 0 || artifact.SizeBytes > runcontrol.MaxArtifactBytes) {
		return errors.New("the artifact's size is out of bounds")
	}
	if output := details.Output; output != nil && ((output.InvocationID == nil) == (output.Occurrence == nil) ||
		(output.Part != nil && (output.Occurrence == nil || output.Part.Index >= output.Part.Count)) || output.Port == "") {
		return errors.New("an output names its port and exactly one of invocation_id and occurrence")
	}
	seen := map[string]bool{}
	for _, seat := range details.Seats {
		if !runseat.ValidWorkspaceToken(seat.SeatID) || !runseat.ValidWorkspaceToken(seat.AttemptID) || seen[seat.SeatID] ||
			(seat.Path != nil && !runseat.ValidWorkspacePath(*seat.Path)) {
			return errors.New("a leg's seats are unique, their paths inputs/…")
		}
		seen[seat.SeatID] = true
	}
	if source := details.Peer.Source; details.Peer.Kind == runseat.WorkspacePeerWorker && (source == nil || seen[source.SeatID]) {
		return errors.New("a write leg from a Worker names its source, not one of its seats")
	}
	if lanePeer := details.Peer.Kind == runseat.WorkspacePeerAgents || details.Peer.Kind == runseat.WorkspacePeerAgent; lanePeer != (len(details.Peer.Lanes) > 0) {
		return errors.New("agent peers, and only they, have lanes")
	}
	if (details.Peer.Kind == runseat.WorkspacePeerStorage) != (details.Peer.Lane != nil) {
		return errors.New("a storage peer, and only it, has a storage lane")
	}
	return nil
}

func (r *RunConnector) HandleWorkspaceOffer(ctx context.Context, payload []byte) {
	defer r.contain("workspace_offer")
	if r.Suspended() {

		log.Printf("ignore action.workspace offer: %v", errSuspended)
		return
	}
	var offer workspaceLegOffer
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&offer); err != nil {
		log.Printf("ignore unreadable action.workspace offer: %v", err)
		return
	}
	now := time.Now()
	if err := checkWorkspaceOffer(offer, now); err != nil {
		log.Printf("ignore action.workspace offer %s: %v", offer.WorkloadID, err)
		return
	}
	details := offer.Details
	if !r.ownHotkey(details.Hotkey) {
		log.Printf("ignore action.workspace offer %s: it is for orchestrator %s", offer.WorkloadID, details.Hotkey)
		return
	}
	r.mu.Lock()
	current := r.workspaces[offer.WorkloadID]
	if current != nil && current.offer.Attempt >= offer.Attempt {
		workerIDs, redelivered := current.workerIDs, current.offer.Attempt == offer.Attempt
		r.mu.Unlock()
		if redelivered {
			r.answerWorkspace(ctx, offer, workerIDs, "")
		}
		return
	}
	if current != nil {
		delete(r.workspaces, offer.WorkloadID)
	}

	leg := &runWorkspaceLeg{offer: offer, parts: map[string]*runWorkspacePart{}, relayed: map[string]int{}, storageRelayed: map[string]int{},
		runtimeSent: map[string]bool{}, artifact: details.Artifact}
	reason := ""
	for _, entry := range details.Seats {
		seat, ok := r.seats[runSeatKey(details.RunID, entry.SeatID)]
		if !ok || seat.attemptID != entry.AttemptID || seat.start == nil || seat.left {
			reason = "seat_unknown: seat " + entry.SeatID + " of attempt " + entry.AttemptID + " is not running here"
			break
		}
		part := leg.parts[seat.workerID]
		if part == nil {
			part = &runWorkspacePart{workerID: seat.workerID, nodeID: seat.nodeID}
			leg.parts[seat.workerID] = part
			leg.workerIDs = append(leg.workerIDs, seat.workerID)
		}
		placed := runseat.WorkspaceSeat{SeatID: entry.SeatID, AttemptID: entry.AttemptID}
		if entry.Path != nil {
			placed.Path = *entry.Path
		}
		part.seats = append(part.seats, placed)
	}
	slices.Sort(leg.workerIDs)
	if reason == "" && leg.artifact == nil {
		leg.artifact = r.producedLocked(details)
	}
	r.mu.Unlock()
	if current != nil {
		r.cancelWorkspace(ctx, current, "replaced by attempt "+strconv.FormatUint(offer.Attempt, 10))
	}
	if reason == "" {
		for _, workerID := range leg.workerIDs {
			if reason = r.workspaceWorkerRefusal(workerID, details); reason != "" {
				break
			}
		}
	}
	if reason == "" && (details.Peer.Kind == runseat.WorkspacePeerAgents || details.Peer.Kind == runseat.WorkspacePeerAgent) {
		if lanes, err := checkWorkspaceLanes(offer, now); err != nil {
			reason = "workspace_unavailable: agent lanes: " + err.Error()
		} else if err := r.redeemWorkspaceLanes(ctx, leg, lanes); err != nil {
			reason = "workspace_unavailable: " + err.Error()
		}
	}
	if reason == "" && details.Peer.Kind == runseat.WorkspacePeerStorage {
		if err := checkWorkspaceStorageLane(offer, now); err != nil {
			reason = "workspace_unavailable: storage lane: " + err.Error()
		} else if err := r.redeemWorkspaceStorageLane(ctx, leg, *details.Peer.Lane); err != nil {
			reason = "workspace_unavailable: " + err.Error()
		}
	}
	if reason != "" {
		r.answerWorkspace(ctx, offer, leg.workerIDs, reason)
		return
	}
	r.mu.Lock()
	if other := r.workspaces[offer.WorkloadID]; other != nil && other.offer.Attempt >= offer.Attempt {

		workerIDs := other.workerIDs
		r.mu.Unlock()
		if other.offer.Attempt == offer.Attempt {
			r.answerWorkspace(ctx, offer, workerIDs, "")
		}
		return
	}
	r.workspaces[offer.WorkloadID] = leg
	r.mu.Unlock()
	if err := r.dispatchWorkspace(ctx, leg); err != nil {
		r.mu.Lock()
		if r.workspaces[offer.WorkloadID] == leg {
			delete(r.workspaces, offer.WorkloadID)
		}
		r.mu.Unlock()
		r.cancelParts(ctx, leg, "refused")
		r.answerWorkspace(ctx, offer, leg.workerIDs, "workspace_unavailable: "+err.Error())
		return
	}

	r.persist()
	r.answerWorkspace(ctx, offer, leg.workerIDs, "")
}

func (r *RunConnector) dispatchWorkspace(ctx context.Context, leg *runWorkspaceLeg) error {
	r.mu.Lock()
	artifact := leg.artifact
	if artifact == nil {
		r.mu.Unlock()
		return nil
	}
	var pending []*runWorkspacePart
	for _, workerID := range leg.workerIDs {
		if part := leg.parts[workerID]; !part.dispatched {
			part.dispatched = true
			pending = append(pending, part)
		}
	}
	r.mu.Unlock()
	offer, details := leg.offer, leg.offer.Details
	now := time.Now()
	for _, part := range pending {
		payload := runseat.Workspace{RunID: details.RunID, TransferID: details.TransferID, WorkloadID: offer.WorkloadID,
			UnitID: offer.UnitID, Attempt: offer.Attempt, Direction: details.Direction, Seats: part.seats, Artifact: *artifact,
			Peer: details.Peer.Kind, Source: details.Peer.Source, Lanes: part.lanes, ExpiresAt: details.ExpiresAt}
		if err := payload.Validate(now); err != nil {
			return fmt.Errorf("Worker %s: %w", part.workerID, err)
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		spec := domain.Spec{
			WorkloadID: workspacePartWorkloadID(offer.WorkloadID, part.workerID), AttemptID: "a" + strconv.FormatUint(offer.Attempt, 10),
			Kind: domain.KindRunWorkspace, Class: domain.ClassJob,
			Source:               domain.Source{System: runseat.SourceSystem, Reference: runseat.WorkspaceReference(details.RunID, offer.WorkloadID)},
			RequiredCapabilities: []string{runseat.WorkspaceCapability},
			Lease:                domain.Lease{OfferExpiresAt: now.Add(30 * time.Second), AssignmentExpiresAt: details.ExpiresAt},
			Security:             domain.SecurityPolicy{TrustProfile: "run-engine-workspace"},
			Payload:              encoded,
		}
		r.mu.Lock()
		part.workloadKey = spec.Key()
		r.mu.Unlock()
		if _, err := r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.Key(), Spec: spec,
			WorkerID: part.workerID, NodeID: part.nodeID}); err != nil {
			return fmt.Errorf("Worker %s refused the leg: %w", part.workerID, err)
		}
	}
	return nil
}

func (r *RunConnector) workspaceWorkerRefusal(workerID string, details workspaceLegDetails) string {
	observation, found := r.registry.Observation(workerID)
	if !found || !slices.Contains(observation.Capabilities, runseat.WorkspaceCapability) {
		return "workspace_unavailable: Worker " + workerID + " serves no workspace legs (run.workspace)"
	}
	if servesThroughRelay(observation.Capabilities) && workspaceLegInbound(details) && !r.serveRelayUp(workerID) {
		return "workspace_unavailable: Worker " + workerID + " has no listener and its serve relay is not up"
	}
	return ""
}

func workspaceLegInbound(details workspaceLegDetails) bool {
	switch details.Peer.Kind {
	case runseat.WorkspacePeerWorkers, runseat.WorkspacePeerAgents, runseat.WorkspacePeerAgent:
		return true
	}
	return false
}

func (r *RunConnector) answerWorkspace(ctx context.Context, offer workspaceLegOffer, workerIDs []string, reason string) {
	if workerIDs == nil {
		workerIDs = []string{}
	}
	result := workspaceProvisioningResult{Type: contracts.RoomWorkloadProvisioningResult,
		SchemaVersion: contracts.RoomWorkloadSchema, Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID,
		Attempt: offer.Attempt, ProvisioningID: fmt.Sprintf("%s/attempt-%d", offer.WorkloadID, offer.Attempt),
		WorkerIDs: workerIDs, Admitted: reason == "", ReportedAt: time.Now().UTC()}
	if reason != "" {
		text := clip(reason, 256)
		result.Reason = &text
		log.Printf("refuse action.workspace leg %s: %s", offer.WorkloadID, reason)
	}
	if err := r.report(ctx, contracts.RoomWorkloadProvisioningResult, result); err != nil {
		log.Printf("answer action.workspace offer %s: %v", offer.WorkloadID, err)
	}
}

func (r *RunConnector) HandleWorkspaceCancel(ctx context.Context, payload []byte) {
	defer r.contain("workspace_cancel")
	var cancel contracts.RoomWorkloadCancelWire
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cancel); err != nil || cancel.Kind != WorkspaceLegKind || cancel.WorkloadID == "" {
		log.Printf("ignore unreadable action.workspace cancellation: %v", err)
		return
	}
	r.mu.Lock()
	leg := r.workspaces[cancel.WorkloadID]
	delete(r.workspaces, cancel.WorkloadID)
	r.mu.Unlock()
	if leg != nil {
		r.cancelWorkspace(ctx, leg, "cancelled")
		r.persist()
	}
}

func (r *RunConnector) cancelWorkspace(ctx context.Context, leg *runWorkspaceLeg, why string) {
	r.cancelParts(ctx, leg, why)
	r.mu.Lock()
	unfinished := false
	for _, part := range leg.parts {
		unfinished = unfinished || !part.done
	}
	r.mu.Unlock()
	var failure *contracts.RoomWorkloadFailure
	if unfinished && leg.offer.Details.Direction == runseat.WorkspaceWrite {
		detail := why
		failure = &contracts.RoomWorkloadFailure{Origin: "orchestrator", Code: "cancelled", Retryable: false, Detail: &detail}
	}
	r.goSafe("workspace_close", func() { r.closeWorkspace(ctx, leg, failure) })
}

func (r *RunConnector) cancelParts(ctx context.Context, leg *runWorkspaceLeg, why string) {
	r.mu.Lock()
	var keys []string
	for _, part := range leg.parts {
		if part.workloadKey != "" && !part.done {
			keys = append(keys, part.workloadKey)
		}
	}
	r.mu.Unlock()
	for _, key := range keys {
		if err := r.tasks.Cancel(ctx, key, "action.workspace "+why); err != nil {
			log.Printf("cancel action.workspace part %s of %s: %v", key, leg.offer.WorkloadID, err)
		}
	}
}

func (r *RunConnector) expireWorkspaces(ctx context.Context, now time.Time) {
	var expired []*runWorkspaceLeg
	r.mu.Lock()
	for workloadID, leg := range r.workspaces {
		if !now.Before(leg.offer.Details.ExpiresAt.Add(runStopMargin)) {
			expired = append(expired, leg)
			delete(r.workspaces, workloadID)
		}
	}
	r.mu.Unlock()
	for _, leg := range expired {
		r.cancelParts(ctx, leg, "expired")
		detail := "the leg expired before its Workers ended it"
		code := "expired"
		if leg.artifact == nil {
			code, detail = "artifact_unavailable", "the producer did not report the output before the leg expired"
		}
		r.goSafe("workspace_close", func() {
			r.closeWorkspace(ctx, leg, &contracts.RoomWorkloadFailure{Origin: "orchestrator", Code: code, Retryable: true, Detail: &detail})
		})
	}
}
