package roomtransfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/storagehttp"
)

type session struct {
	transfer contracts.RoomTransfer
	token    string
	now      func() time.Time
	mu       sync.Mutex

	window    int64
	chunks    map[int64]*chunk
	completed map[int64]*completedChunk
	expected  int64

	reading map[int64]bool

	relay   *relayChunk
	failure *contracts.SourceFailureReceipt

	targetFailures map[string]contracts.TargetFailureReceipt

	observations map[string][]contracts.RoomPeerObservation
	changed      chan struct{}

	notify chan struct{}
	closed chan struct{}
	hold   time.Duration

	sourceExpiresAt atomic.Int64
	targetExpiresAt map[string]*atomic.Int64
	reportExpiry    func(time.Time)
}

type chunk struct {
	payload []byte
	source  contracts.SourceRangeReceipt
	targets map[string]contracts.TargetRangeReceipt
	finals  map[string]contracts.FinalTargetReceipt
}

type completedChunk struct {
	source  contracts.SourceRangeReceipt
	targets map[string]contracts.TargetRangeReceipt
	finals  map[string]contracts.FinalTargetReceipt
}

type targetResponse struct {
	RangeReceipt contracts.TargetRangeReceipt  `json:"range_receipt"`
	FinalReceipt *contracts.FinalTargetReceipt `json:"final_receipt,omitempty"`

	PeerObservation json.RawMessage `json:"peer_observation,omitempty"`
}

func (s *session) ServeHTTP(response http.ResponseWriter, request *http.Request, parts []string) {
	if !secureEqual(bearer(request), s.token) {
		refuseUnauthenticated(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	if len(parts) == 3 && parts[0] == "source" && parts[1] == "chunks" && request.Method == http.MethodPost {
		s.acceptSource(response, request, parts[2])
		return
	}
	if len(parts) == 3 && parts[0] == "source" && parts[1] == "failures" && request.Method == http.MethodPost {
		s.acceptSourceFailure(response, request, parts[2])
		return
	}
	if len(parts) == 4 && parts[0] == "targets" && parts[2] == "chunks" && request.Method == http.MethodGet {
		s.sendTargetChunk(response, request, parts[1], parts[3])
		return
	}
	if len(parts) == 5 && parts[0] == "targets" && parts[2] == "chunks" && parts[4] == "receipt" && request.Method == http.MethodPost {
		s.acceptTargetReceipt(response, request, parts[1], parts[3])
		return
	}
	if len(parts) == 4 && parts[0] == "targets" && parts[2] == "failures" && request.Method == http.MethodPost {
		s.acceptTargetFailure(response, request, parts[1], parts[3])
		return
	}
	http.NotFound(response, request)
}

func (s *session) acceptSource(response http.ResponseWriter, request *http.Request, rawIndex string) {
	index, err := s.authorizeSource(request, rawIndex)
	if err != nil {
		refuseUnreadBody(response, err.Error(), http.StatusForbidden)
		return
	}
	offset, length := contracts.ChunkRange(s.transfer.FileSizeBytes, s.transfer.ChunkSizeBytes, index)
	receipt, err := decodeHeader[contracts.SourceRangeReceipt](request.Header.Get("X-Beam-Source-Receipt"))
	reason := ""
	if err != nil {
		reason = "decode"
	} else if receipt.TransferID != s.transfer.TransferID {
		reason = "transfer_id"
	} else if receipt.LaneID != s.transfer.LaneID {
		reason = "lane_id"
	} else if receipt.ChunkIndex != index {
		reason = "chunk_index"
	} else if receipt.Offset != offset {
		reason = "offset"
	} else if receipt.Length != length {
		reason = "length"
	} else if receipt.LeaseID != s.transfer.SourceLease.LeaseID {
		reason = "lease_id"
	} else if verifyErr := receipt.Verify(s.transfer.SourceLease.AgentPublicKey, s.now().UTC()); verifyErr != nil {
		reason = "signature_or_public_key"
	}
	if reason != "" {
		log.Printf("room transfer rejected source receipt: reason=%s transfer_id=%s lane_id=%s chunk=%d expected_key=%s receipt_key=%s",
			reason, s.transfer.TransferID, s.transfer.LaneID, index, publicKeyFingerprint(s.transfer.SourceLease.AgentPublicKey), publicKeyFingerprint(receipt.AgentPublicKey))
		refuseUnreadBody(response, "invalid signed source receipt", http.StatusBadRequest)
		return
	}
	wireLength := length
	if s.transfer.Protection.Valid() {
		wireLength += protectedChunkOverhead
	}
	hold := time.NewTimer(s.holdLimit())
	defer hold.Stop()
	for {
		s.mu.Lock()
		stored := s.chunks[index]
		if completed := s.completed[index]; completed != nil {
			stored = &chunk{source: completed.source}
		}
		if stored != nil {
			s.mu.Unlock()
			if stored.source.RangeSHA256 != receipt.RangeSHA256 {
				refuseUnreadBody(response, "source retry hash mismatch", http.StatusConflict)
				return
			}
			refuseUnreadBody(response, "", http.StatusNoContent)
			return
		}

		if index == s.expected && s.relay == nil && !s.reading[index] {
			relay := newRelayChunk(index, receipt, wireLength)
			s.relay = relay
			s.signalLocked()
			s.mu.Unlock()
			s.receiveSource(response, request, relay, length)
			return
		}
		if index > s.expected && index < s.expected+s.window && !s.reading[index] {

			s.reading[index] = true
			s.mu.Unlock()
			s.bufferSource(response, request, index, receipt, wireLength, length)
			return
		}
		wait := s.waitLocked()
		s.mu.Unlock()
		select {
		case <-wait:
		case <-request.Context().Done():
			return
		case <-s.closed:
			refuseUnreadBody(response, "room transfer session ended", http.StatusNotFound)
			return
		case <-hold.C:
			refuseUnreadBody(response, "source chunk is not ready", http.StatusTooEarly)
			return
		}
	}
}

func (s *session) receiveSource(response http.ResponseWriter, request *http.Request, relay *relayChunk, plaintextLength int64) {
	verified := relay.receive(request.Body, s.transfer.Protection, plaintextLength)
	s.mu.Lock()
	s.relay = nil
	if verified {
		s.chunks[relay.index] = &chunk{payload: relay.payload, source: relay.receipt,
			targets: make(map[string]contracts.TargetRangeReceipt), finals: make(map[string]contracts.FinalTargetReceipt)}
	}
	relay.finish(verified)
	s.signalLocked()
	s.mu.Unlock()
	if !verified {
		http.Error(response, "invalid protected source chunk", http.StatusBadRequest)
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func (s *session) bufferSource(response http.ResponseWriter, request *http.Request, index int64,
	receipt contracts.SourceRangeReceipt, wireLength, plaintextLength int64) {
	payload, readErr := storagehttp.ReadExact(request.Body, wireLength)
	digest := sha256.Sum256(payload)
	s.mu.Lock()
	delete(s.reading, index)
	if readErr != nil || !validProtectedChunk(payload, s.transfer.Protection, plaintextLength) || receipt.RangeSHA256 != hex.EncodeToString(digest[:]) {
		s.signalLocked()
		s.mu.Unlock()
		http.Error(response, "invalid protected source chunk", http.StatusBadRequest)
		return
	}
	s.chunks[index] = &chunk{payload: payload, source: receipt,
		targets: make(map[string]contracts.TargetRangeReceipt), finals: make(map[string]contracts.FinalTargetReceipt)}
	s.signalLocked()
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func refuseUnreadBody(response http.ResponseWriter, message string, status int) {
	response.Header().Set("Connection", "close")
	if message == "" {
		response.WriteHeader(status)
		return
	}
	http.Error(response, message, status)
}

func refuseUnauthenticated(response http.ResponseWriter, message string, status int) {
	_ = http.NewResponseController(response).SetReadDeadline(time.Now())
	refuseUnreadBody(response, message, status)
}

func publicKeyFingerprint(value string) string {
	if value == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:6])
}
func (s *session) acceptSourceFailure(response http.ResponseWriter, request *http.Request, rawIndex string) {
	index, err := s.authorizeSource(request, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var receipt contracts.SourceFailureReceipt
	if err := decodeJSON(request, &receipt); err != nil || receipt.TransferID != s.transfer.TransferID ||
		receipt.LaneID != s.transfer.LaneID || receipt.ChunkIndex != index || receipt.LeaseID != s.transfer.SourceLease.LeaseID ||
		receipt.Verify(s.transfer.SourceLease.AgentPublicKey, s.now().UTC()) != nil {
		http.Error(response, "invalid signed source failure", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.failure = &receipt
	s.signalLocked()
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func (s *session) sendTargetChunk(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	memberID, index, _, err := s.authorizeTarget(request, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	hold := time.NewTimer(s.holdLimit())
	defer hold.Stop()
	for {
		s.mu.Lock()
		if current := s.chunks[index]; current != nil {

			payload := current.payload
			digest := current.source.RangeSHA256
			s.mu.Unlock()
			writeChunkHeaders(response, len(payload), digest, memberID)
			_, _ = response.Write(payload)
			return
		}
		if relay := s.relay; relay != nil && relay.index == index {
			s.mu.Unlock()
			relay.stream(response, request, memberID)
			return
		}
		if s.completed[index] != nil || index < s.expected {
			s.mu.Unlock()
			http.Error(response, "source chunk is not ready", http.StatusTooEarly)
			return
		}
		wait := s.waitLocked()
		s.mu.Unlock()
		select {
		case <-wait:
		case <-request.Context().Done():
			return
		case <-s.closed:
			http.Error(response, "room transfer session ended", http.StatusNotFound)
			return
		case <-hold.C:
			http.Error(response, "source chunk is not ready", http.StatusTooEarly)
			return
		}
	}
}

func (s *session) acceptTargetReceipt(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	memberID, index, target, err := s.authorizeTarget(request, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var value targetResponse
	if err := decodeJSON(request, &value); err != nil {
		http.Error(response, "invalid target receipt", http.StatusBadRequest)
		return
	}
	observation, observed := s.peerObservation(value.PeerObservation, memberID, target)
	s.mu.Lock()
	current := s.chunks[index]
	if current == nil {
		completed := s.completed[index]
		if completed == nil || !validTargetResponse(value, memberID, index, s.transfer, target, completed.source.RangeSHA256, s.now().UTC()) {
			s.mu.Unlock()
			http.Error(response, "target receipt does not match delivered bytes", http.StatusBadRequest)
			return
		}
		s.mu.Unlock()
		response.WriteHeader(http.StatusNoContent)
		return
	}
	if !validTargetResponse(value, memberID, index, s.transfer, target, current.source.RangeSHA256, s.now().UTC()) {
		s.mu.Unlock()
		http.Error(response, "target receipt does not match delivered bytes", http.StatusBadRequest)
		return
	}
	if value.FinalReceipt != nil {
		current.finals[memberID] = *value.FinalReceipt
	}
	if observed {
		if s.observations == nil {
			s.observations = make(map[string][]contracts.RoomPeerObservation)
		}
		s.observations[memberID], _ = contracts.AddRoomPeerObservation(s.observations[memberID], observation)
	}
	current.targets[memberID] = value.RangeReceipt
	s.signalLocked()
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func (s *session) peerObservation(raw json.RawMessage, memberID string, target contracts.RoomTransferDestination) (contracts.RoomPeerObservation, bool) {
	var observation contracts.RoomPeerObservation
	if len(raw) == 0 || string(raw) == "null" {
		return observation, false
	}
	err := json.Unmarshal(raw, &observation)
	if err == nil {
		err = observation.Validate(s.transfer.TransferID, s.transfer.LaneID, s.transfer.ChunkStart, s.transfer.ChunkEnd, target.Lease)
	}
	if err != nil {
		log.Printf("room transfer dropped peer observation: transfer_id=%s lane_id=%s member=%s reason=%v",
			s.transfer.TransferID, s.transfer.LaneID, memberID, err)
		return observation, false
	}
	return observation, true
}

func (s *session) peerObservations(memberID string) []contracts.RoomPeerObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observations[memberID]
}

func (s *session) acceptTargetFailure(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	memberID, index, target, err := s.authorizeTarget(request, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var receipt contracts.TargetFailureReceipt
	if err := decodeJSON(request, &receipt); err != nil || target.Lease.Storage != nil || receipt.TransferID != s.transfer.TransferID ||
		receipt.LaneID != s.transfer.LaneID || receipt.ChunkIndex != index || receipt.TargetMemberID != memberID ||
		receipt.LeaseID != target.Lease.LeaseID || receipt.Verify(target.Lease.AgentPublicKey, s.now().UTC()) != nil {
		http.Error(response, "invalid signed target failure", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if _, exists := s.targetFailures[memberID]; !exists {
		s.targetFailures[memberID] = receipt
		s.signalLocked()
	}
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func (s *session) authorizeSource(request *http.Request, rawIndex string) (int64, error) {
	index, err := strconv.ParseInt(rawIndex, 10, 64)
	if err != nil || index < s.transfer.ChunkStart || index > s.transfer.ChunkEnd ||
		!s.now().UTC().Before(s.sourceExpiry()) ||
		!secureEqual(request.Header.Get("X-Beam-Path-Token"), pathToken(s.transfer.SourceLease)) {
		return 0, errors.New("source path is not authorized")
	}
	return index, nil
}

func (s *session) authorizeTarget(request *http.Request, rawMember, rawIndex string) (string, int64, contracts.RoomTransferDestination, error) {
	memberID, err := url.PathUnescape(rawMember)
	if err != nil {
		return "", 0, contracts.RoomTransferDestination{}, errors.New("invalid target member")
	}
	index, err := strconv.ParseInt(rawIndex, 10, 64)
	if err != nil || index < s.transfer.ChunkStart || index > s.transfer.ChunkEnd {
		return "", 0, contracts.RoomTransferDestination{}, errors.New("invalid target chunk")
	}
	for _, target := range s.transfer.Targets {
		if target.MemberID == memberID && s.now().UTC().Before(s.targetExpiry(memberID)) &&
			secureEqual(request.Header.Get("X-Beam-Path-Token"), pathToken(target.Lease)) {
			return memberID, index, target, nil
		}
	}
	return "", 0, contracts.RoomTransferDestination{}, errors.New("target path is not authorized")
}

func (s *session) trackLeases() {
	s.sourceExpiresAt.Store(s.transfer.SourceLease.ExpiresAt.UnixNano())
	s.targetExpiresAt = make(map[string]*atomic.Int64, len(s.transfer.Targets))
	for _, target := range s.transfer.Targets {
		expiry := &atomic.Int64{}
		expiry.Store(target.Lease.ExpiresAt.UnixNano())
		s.targetExpiresAt[target.MemberID] = expiry
	}
}

func (s *session) current() contracts.RoomTransfer {
	transfer := s.transfer
	transfer.SourceLease.ExpiresAt = s.sourceExpiry()
	transfer.Targets = append([]contracts.RoomTransferDestination(nil), s.transfer.Targets...)
	for index := range transfer.Targets {
		transfer.Targets[index].Lease.ExpiresAt = s.targetExpiry(transfer.Targets[index].MemberID)
	}
	return transfer
}

func (s *session) sourceExpiry() time.Time {
	if expiry := s.sourceExpiresAt.Load(); expiry != 0 {
		return time.Unix(0, expiry).UTC()
	}
	return s.transfer.SourceLease.ExpiresAt
}

func (s *session) targetExpiry(memberID string) time.Time {
	if expiry := s.targetExpiresAt[memberID]; expiry != nil {
		return time.Unix(0, expiry.Load()).UTC()
	}
	for _, target := range s.transfer.Targets {
		if target.MemberID == memberID {
			return target.Lease.ExpiresAt
		}
	}
	return time.Time{}
}

func (s *session) extend(transfer contracts.RoomTransfer, expiresAt time.Time) {
	s.sourceExpiresAt.Store(transfer.SourceLease.ExpiresAt.UnixNano())
	for _, target := range transfer.Targets {
		if expiry := s.targetExpiresAt[target.MemberID]; expiry != nil {
			expiry.Store(target.Lease.ExpiresAt.UnixNano())
		}
	}
	if s.reportExpiry != nil {
		s.reportExpiry(expiresAt)
	}
}

func (s *session) waitForSource(ctx context.Context, index int64) (*chunk, error) {
	for {
		s.mu.Lock()
		if s.failure != nil {
			failure := *s.failure
			s.mu.Unlock()
			return nil, &sourceFailureError{receipt: failure}
		}
		if current := s.chunks[index]; current != nil {
			s.mu.Unlock()
			return current, nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-s.changed:
		}
	}
}

func (s *session) release(index int64) {
	s.mu.Lock()
	if current := s.chunks[index]; current != nil {
		s.completed[index] = &completedChunk{source: current.source, targets: current.targets, finals: current.finals}
		delete(s.chunks, index)
		if index == s.expected {
			s.expected++
			for s.completed[s.expected] != nil {
				s.expected++
			}
		}
		s.signalLocked()
	}
	s.mu.Unlock()
}

func validTargetResponse(value targetResponse, memberID string, index int64, transfer contracts.RoomTransfer,
	target contracts.RoomTransferDestination, sourceHash string, now time.Time) bool {
	if value.RangeReceipt.TargetMemberID != memberID || value.RangeReceipt.TransferID != transfer.TransferID ||
		value.RangeReceipt.LaneID != transfer.LaneID || value.RangeReceipt.ChunkIndex != index ||
		value.RangeReceipt.RangeSHA256 != sourceHash || value.RangeReceipt.LeaseID != target.Lease.LeaseID ||
		value.RangeReceipt.Verify(target.Lease.AgentPublicKey, now) != nil {
		return false
	}
	return value.FinalReceipt == nil || (value.FinalReceipt.TransferID == transfer.TransferID &&
		value.FinalReceipt.TargetMemberID == memberID && value.FinalReceipt.FileSizeBytes == transfer.FileSizeBytes &&
		value.FinalReceipt.Verify(target.Lease.AgentPublicKey, now) == nil)
}
func (s *session) signalLocked() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
	if s.notify != nil {
		close(s.notify)
		s.notify = nil
	}
}

func (s *session) holdLimit() time.Duration {
	if s.hold > 0 {
		return s.hold
	}
	return requestHoldLimit
}

func (s *session) waitLocked() <-chan struct{} {
	if s.notify == nil {
		s.notify = make(chan struct{})
	}
	return s.notify
}

type sourceFailureError struct {
	receipt contracts.SourceFailureReceipt
}

func (e *sourceFailureError) Error() string { return e.receipt.Code }

func (s *session) targetFailed(memberID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, failed := s.targetFailures[memberID]
	return failed
}

func (s *session) allTargetsFailed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, target := range s.transfer.Targets {
		if _, failed := s.targetFailures[target.MemberID]; !failed {
			return false
		}
	}
	return true
}

func (s *session) withTargetFailures(failures []contracts.RoomFailure) []contracts.RoomFailure {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.targetFailures) == 0 {
		return failures
	}
	result := make([]contracts.RoomFailure, 0, len(failures)+len(s.targetFailures))
	for _, failure := range failures {
		if _, signed := s.targetFailures[failure.TargetMemberID]; !signed {
			result = append(result, failure)
		}
	}
	members := make([]string, 0, len(s.targetFailures))
	for memberID := range s.targetFailures {
		members = append(members, memberID)
	}
	sort.Strings(members)
	for _, memberID := range members {
		receipt := s.targetFailures[memberID]
		result = append(result, contracts.RoomFailure{Origin: "target_agent", Code: receipt.Code, Retryable: true,
			TargetMemberID: memberID, ChunkIndices: []int64{receipt.ChunkIndex}, TargetFailureReceipt: &receipt})
	}
	return result
}

func sourceFailure(err error, index int64) []contracts.RoomFailure {
	failure := contracts.RoomFailure{Origin: "source_agent", Code: "source_disconnected", Retryable: true,
		ChunkIndices: []int64{index}, Detail: err.Error()}
	var signed *sourceFailureError
	if errors.As(err, &signed) {
		failure.Code, failure.Retryable, failure.SourceFailureReceipt = signed.receipt.Code, false, &signed.receipt
	}
	return []contracts.RoomFailure{failure}
}
