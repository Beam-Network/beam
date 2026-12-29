package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type RoomWorkloadReporter interface {
	ReportRoomWorkload(ctx context.Context, messageType string, payload any) error
}

type ExchangeSessionHandler interface {
	HandleExchangeOffer(ctx context.Context, payload []byte)
	HandleExchangeCancel(ctx context.Context, payload []byte)
	HandleWorkspaceOffer(ctx context.Context, payload []byte)
	HandleWorkspaceCancel(ctx context.Context, payload []byte)
	SetRoomWorkloadReporter(RoomWorkloadReporter)
}

func (r *RunConnector) SetRoomWorkloadReporter(reporter RoomWorkloadReporter) {
	r.mu.Lock()
	r.reporter = reporter
	r.mu.Unlock()
}

func (r *RunConnector) report(ctx context.Context, messageType string, payload any) error {
	r.mu.Lock()
	reporter := r.reporter
	r.mu.Unlock()
	if reporter == nil {
		return errors.New("the BeamCore control session is not open")
	}
	return reporter.ReportRoomWorkload(ctx, messageType, payload)
}

func checkExchangeOffer(offer exchangeSessionOffer, now time.Time) error {
	details := offer.Details
	source := offer.PathAuthorizations.Source
	switch {
	case offer.Type != contracts.RoomWorkloadOffer || offer.SchemaVersion != contracts.RoomWorkloadSchema || offer.Kind != ExchangeSessionKind:
		return errors.New("not an action.exchange room workload offer")
	case offer.WorkloadID == "" || offer.RoomID == "" || details.RunID == "" || details.Hotkey == "":
		return errors.New("the offer names no session, room, run or orchestrator")
	case offer.UnitID != details.Hotkey || offer.SourceMemberID != details.Hotkey || offer.ChannelID != details.RunID:
		return errors.New("unit_id and source_member_id are the orchestrator's hotkey, channel_id the run")
	case offer.AuthorizationEpoch != offer.Epoch || offer.PlanEpoch != offer.Epoch ||
		offer.DestinationSnapshot.SnapshotVersion != offer.Epoch || offer.Attempt == 0:
		return errors.New("the epochs are not the run's membership epoch")
	case len(offer.DestinationSnapshot.Targets) != 0 || len(offer.PathAuthorizations.Targets) != 0:
		return errors.New("an exchange session lists its seats in details, no targets")
	case source.PathID != offer.WorkloadID || source.Role != "source" || source.Protocol != runseat.ExchangeProtocol ||
		source.CoordinatorSignature == "" || !now.Before(source.ExpiresAt):
		return errors.New("the source path authorization does not authorize this session")
	case offer.RequiredCapacity.Capability != runseat.ExchangeCapability || offer.RequiredCapacity.Units != int64(len(details.Seats)):
		return errors.New("the required capacity is action.exchange for every seat")
	case !now.Before(offer.OfferExpiresAt) || !now.Before(details.ExpiresAt):
		return errors.New("the offer or the session has expired")
	case len(details.Seats) < 1 || len(details.Seats) > exchangeMaxSeats || (len(details.Seats) < 2 && details.Cross == nil):
		return fmt.Errorf("a session lists 2 to %d seats, or one that pairs with seats of other orchestrators (cross)", exchangeMaxSeats)
	case details.Protocols != nil && !slices.Equal(details.Protocols, []string{runseat.ExchangeProtocol, runseat.StreamProtocol}):
		return fmt.Errorf("the session's protocols are %s and %s", runseat.ExchangeProtocol, runseat.StreamProtocol)
	}
	seen, ranks := map[string]bool{}, map[string]bool{}
	for _, seat := range details.Seats {
		if seat.SeatID == "" || seat.AttemptID == "" || seat.GroupID == "" || seen[seat.SeatID] {
			return errors.New("the session's seats are named once each, with their group")
		}
		rank := fmt.Sprintf("%s/%d", seat.GroupID, seat.Rank)
		if ranks[rank] {
			return errors.New("a rank is unique within its group")
		}
		seen[seat.SeatID], ranks[rank] = true, true
	}
	if details.Cross != nil {
		return checkExchangeCross(details, seen)
	}
	return nil
}

const exchangeMaxPlanVersion = math.MaxUint32

var (
	circuitToken    = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	circuitNodeID   = regexp.MustCompile(`^node_[A-Za-z0-9_-]{27}$`)
	circuitEndpoint = regexp.MustCompile(`^[\x21-\x7e]+:[0-9]{1,5}$`)
	laneKeyText     = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
)

func checkExchangeCross(details exchangeSessionDetails, seats map[string]bool) error {
	cross := details.Cross
	switch {
	case !circuitToken.MatchString(cross.Token):
		return errors.New("the cross token is 32 bytes, base64url without padding")
	case cross.PlanVersion < 1 || cross.PlanVersion > exchangeMaxPlanVersion:
		return fmt.Errorf("the cross plan version is 1 to %d", uint64(exchangeMaxPlanVersion))
	case len(cross.Peers) < 1 || len(cross.Peers) > exchangeMaxCrossPeers:
		return fmt.Errorf("a cross names 1 to %d seats of other orchestrators", exchangeMaxCrossPeers)
	}
	identities, endpoints := map[string]string{}, map[string]string{}
	for _, peer := range cross.Peers {

		identity := peer.NodeID + " " + peer.LaneKey
		if peer.Endpoint != "" {
			if known := endpoints[peer.WorkerID]; known != "" && known != peer.Endpoint {
				return errors.New("the cross peers of one Worker name its one circuit identity and lane key")
			}
			endpoints[peer.WorkerID] = peer.Endpoint
		}
		switch {
		case peer.SeatID == "" || peer.AttemptID == "" || peer.WorkerID == "" || seats[peer.SeatID]:
			return errors.New("the cross peers are seats of the run outside the session, named once each, with their attempt and Worker")
		case peer.Hotkey == "" || strings.EqualFold(peer.Hotkey, details.Hotkey):
			return errors.New("a cross peer is a seat of another orchestrator")
		case !circuitNodeID.MatchString(peer.NodeID):
			return errors.New("a cross peer names its Worker's circuit node id")
		case peer.Endpoint != "" && (len(peer.Endpoint) > 255 || !circuitEndpoint.MatchString(peer.Endpoint)):

			return errors.New("a cross peer names its Worker's circuit endpoint (host:port), or none")
		case !laneKeyText.MatchString(peer.LaneKey):
			return errors.New("a cross peer names its Worker's lane key (a base64 Ed25519 public key)")
		case identities[peer.WorkerID] != "" && identities[peer.WorkerID] != identity:
			return errors.New("the cross peers of one Worker name its one circuit identity and lane key")
		}
		seats[peer.SeatID], identities[peer.WorkerID] = true, identity
	}
	return nil
}

func (r *RunConnector) HandleExchangeOffer(ctx context.Context, payload []byte) {
	defer r.contain("exchange_offer")
	if r.Suspended() {

		log.Printf("ignore action.exchange offer: %v", errSuspended)
		return
	}
	var offer exchangeSessionOffer
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&offer); err != nil {
		log.Printf("ignore unreadable action.exchange offer: %v", err)
		return
	}
	now := time.Now()
	if err := checkExchangeOffer(offer, now); err != nil {
		log.Printf("ignore action.exchange offer %s: %v", offer.WorkloadID, err)
		return
	}
	if !r.ownHotkey(offer.Details.Hotkey) {
		log.Printf("ignore action.exchange offer %s: it is for orchestrator %s", offer.WorkloadID, offer.Details.Hotkey)
		return
	}
	details := offer.Details
	r.mu.Lock()
	current := r.sessions[offer.WorkloadID]
	if current != nil && (current.offer.Epoch > offer.Epoch || (current.offer.Epoch == offer.Epoch && current.offer.Attempt > offer.Attempt) ||
		olderCross(current.offer.Details.Cross, details.Cross)) {
		r.mu.Unlock()
		log.Printf("ignore action.exchange offer %s: epoch %d attempt %d is older than the admitted one", offer.WorkloadID, offer.Epoch, offer.Attempt)
		return
	}

	workerIDs, reason := []string{}, ""
	for _, entry := range details.Seats {
		seat, ok := r.seats[runSeatKey(details.RunID, entry.SeatID)]
		if !ok || seat.attemptID != entry.AttemptID || seat.groupID != entry.GroupID {
			reason = "seat_unknown: seat " + entry.SeatID + " of attempt " + entry.AttemptID + " is not held here for group " + entry.GroupID
			break
		}
		if !slices.Contains(workerIDs, seat.workerID) {
			workerIDs = append(workerIDs, seat.workerID)
		}
	}
	slices.Sort(workerIDs)
	var replaced []string
	if reason == "" {
		for workloadID, other := range r.sessions {
			if workloadID != offer.WorkloadID && other.offer.Details.RunID == details.RunID {

				replaced = append(replaced, workloadID)
			}
		}
		slices.Sort(replaced)
		if current == nil {
			current = &exchangeSession{}
			r.sessions[offer.WorkloadID] = current
		}
		current.offer, current.workerIDs = offer, workerIDs
		current.pending = current.pending || len(replaced) > 0
	}
	r.mu.Unlock()
	if len(replaced) > 0 {

		for _, workloadID := range replaced {
			r.closeSession(ctx, workloadID, "replaced by "+offer.WorkloadID, false)
		}
		r.mu.Lock()
		if session := r.sessions[offer.WorkloadID]; session != nil {
			session.pending = false
		}
		r.mu.Unlock()
	}
	if reason == "" {
		if err := r.updateExchange(ctx, details.RunID); err != nil {
			reason = "circuit_unavailable: " + err.Error()
			r.mu.Lock()
			if session := r.sessions[offer.WorkloadID]; session != nil && session.offer.Epoch == offer.Epoch {
				delete(r.sessions, offer.WorkloadID)
			}
			r.mu.Unlock()
		}
	}

	r.persist()

	result := exchangeProvisioningResult{Type: contracts.RoomWorkloadProvisioningResult,
		SchemaVersion: contracts.RoomWorkloadSchema, Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID,
		Epoch: offer.Epoch, Attempt: offer.Attempt, ProvisioningID: fmt.Sprintf("%s/epoch-%d/attempt-%d", offer.WorkloadID, offer.Epoch, offer.Attempt),
		WorkerIDs: workerIDs, Admitted: reason == "", ReportedAt: now.UTC()}
	if reason != "" {
		text := clip(reason, 256)
		result.Reason = &text
		log.Printf("refuse action.exchange session %s: %s", offer.WorkloadID, reason)
	}
	if err := r.report(ctx, contracts.RoomWorkloadProvisioningResult, result); err != nil {
		log.Printf("answer action.exchange offer %s: %v", offer.WorkloadID, err)
	}
	if reason == "" && slices.Contains(details.Protocols, runseat.StreamProtocol) {

		r.streamsAgain(ctx, details.RunID)
	}
}

func (r *RunConnector) HandleExchangeCancel(ctx context.Context, payload []byte) {
	defer r.contain("exchange_cancel")
	var cancel contracts.RoomWorkloadCancelWire
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cancel); err != nil || cancel.Kind != ExchangeSessionKind || cancel.WorkloadID == "" {
		log.Printf("ignore unreadable action.exchange cancellation: %v", err)
		return
	}
	r.closeSession(ctx, cancel.WorkloadID, "cancelled", true)
}

func (r *RunConnector) closeSession(ctx context.Context, workloadID, why string, updateCircuit bool) {
	r.mu.Lock()
	session := r.sessions[workloadID]
	if session == nil {
		r.mu.Unlock()
		return
	}
	session.closing = true
	r.mu.Unlock()

	r.persist()
	r.relaySession(ctx, workloadID)
	r.mu.Lock()
	if r.sessions[workloadID] == session {
		delete(r.sessions, workloadID)
	}
	r.mu.Unlock()
	r.persist()
	offer := session.offer
	result := exchangeResult{Type: contracts.RoomWorkloadResultType,
		SchemaVersion: contracts.RoomWorkloadSchema, Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID,
		Epoch: offer.Epoch, Attempt: offer.Attempt, WorkerIDs: session.workerIDs,
		ResultID:   fmt.Sprintf("%s/result/epoch-%d/attempt-%d", offer.WorkloadID, offer.Epoch, offer.Attempt),
		ReportedAt: time.Now().UTC(), Details: exchangeResultDetail{Files: session.files, Bytes: session.bytes},
		Failures: []contracts.RoomWorkloadFailure{}}
	if err := r.report(ctx, contracts.RoomWorkloadResultType, result); err != nil {
		log.Printf("close action.exchange session %s: %v", workloadID, err)
	}
	log.Printf("action.exchange session %s closed (%s): %d files, %d bytes", workloadID, why, session.files, session.bytes)
	if !updateCircuit {
		return
	}
	if err := r.updateExchange(ctx, offer.Details.RunID); err != nil {
		log.Printf("exchange circuit of run %s: %v", offer.Details.RunID, err)
	}
}

func (r *RunConnector) expireSessions(ctx context.Context, now time.Time) {
	var expired []string
	r.mu.Lock()
	for workloadID, session := range r.sessions {
		if !now.Before(session.offer.Details.ExpiresAt) {
			expired = append(expired, workloadID)
		}
	}
	r.mu.Unlock()
	for _, workloadID := range expired {
		r.closeSession(ctx, workloadID, "expired", true)
	}
}

func (r *RunConnector) takeReceipts(runID string, receipts []runseat.Receipt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, receipt := range receipts {
		session := r.sessionOfLocked(runID, receipt.FromSeat)
		if session == nil {
			log.Printf("drop exchange receipt of run %s: sender seat %s is in no session", runID, receipt.FromSeat)
			continue
		}
		session.receipts = append(session.receipts, receipt)
		session.files++
		session.bytes += receipt.SizeBytes
	}
}

func (r *RunConnector) sessionOfLocked(runID, seatID string) *exchangeSession {
	var pending *exchangeSession
	for _, session := range r.sessions {
		if session.closing || session.offer.Details.RunID != runID || !slices.ContainsFunc(session.offer.Details.Seats, func(seat exchangeSessionSeat) bool {
			return seat.SeatID == seatID
		}) {
			continue
		}
		if !session.pending {
			return session
		}
		pending = session
	}
	return pending
}

func (r *RunConnector) relayReceipts(ctx context.Context) {
	r.mu.Lock()
	var pending []string
	for workloadID, session := range r.sessions {
		if len(session.receipts) > 0 && !session.pending && !session.closing {
			pending = append(pending, workloadID)
		}
	}
	r.mu.Unlock()
	slices.Sort(pending)
	for _, workloadID := range pending {
		r.relaySession(ctx, workloadID)
	}
}

func (r *RunConnector) relaySession(ctx context.Context, workloadID string) {
	for {
		r.mu.Lock()
		session := r.sessions[workloadID]
		if session == nil || len(session.receipts) == 0 {
			r.mu.Unlock()
			return
		}
		count := min(len(session.receipts), exchangeReceiptsPerProgress)
		if r.writesAhead() {

			count = min(count, int(max(session.persistedThrough-session.receiptBase, 0)))
		}
		if count == 0 {
			r.mu.Unlock()
			return
		}
		batch := append([]runseat.Receipt(nil), session.receipts[:count]...)
		session.progressSeq++
		offer, workerIDs, sequence := session.offer, session.workerIDs, session.progressSeq
		r.mu.Unlock()
		delta := int64(0)
		for _, receipt := range batch {
			delta += receipt.SizeBytes
		}
		progress := exchangeProgress{Type: contracts.RoomWorkloadProgressType,
			SchemaVersion: contracts.RoomWorkloadSchema, Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID,
			Epoch: offer.Epoch, Attempt: offer.Attempt, WorkerIDs: workerIDs,
			ProgressID: fmt.Sprintf("%s/epoch-%d/attempt-%d/%d", offer.WorkloadID, offer.Epoch, offer.Attempt, sequence),
			ReportedAt: time.Now().UTC(), Details: exchangeProgressDetail{Receipts: batch, BytesDelta: delta}}
		if err := r.report(ctx, contracts.RoomWorkloadProgressType, progress); err != nil {
			log.Printf("relay %d exchange receipts of session %s: %v", len(batch), workloadID, err)
			return
		}
		r.mu.Lock()
		if current := r.sessions[workloadID]; current == session {
			session.receipts = session.receipts[count:]
			session.receiptBase += int64(count)
		}
		r.mu.Unlock()
	}
}
