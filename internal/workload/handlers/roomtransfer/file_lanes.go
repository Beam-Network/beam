package roomtransfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

const fileLaneTransferTimeout = 30 * time.Minute

type FileLane struct {
	TransferID string
	LaneID     string

	Role string

	TargetMemberID string

	Lease          contracts.TunnelLease
	FileSizeBytes  int64
	ChunkSizeBytes int64
}

func (lane FileLane) ChunkCount() int64 {
	if lane.ChunkSizeBytes <= 0 {
		return 0
	}
	return (lane.FileSizeBytes + lane.ChunkSizeBytes - 1) / lane.ChunkSizeBytes
}

type FileLaneState struct {
	LaneID  string
	Ended   bool
	Final   *contracts.FinalTargetReceipt
	Failure *contracts.RoomFailure

	Chunks int64
}

type FileLanes struct {
	token string
	now   func() time.Time
	moved func(int64)

	mu      sync.Mutex
	lanes   []*fileLane
	changed chan struct{}
}

type fileLane struct {
	FileLane
	pathToken string

	path     string
	digests  []string
	manifest string
	ranges   map[int64]contracts.TargetRangeReceipt

	sink      io.WriterAt
	received  map[int64]contracts.SourceRangeReceipt
	accepting map[int64]bool
	final     *contracts.FinalTargetReceipt
	failure   *contracts.RoomFailure
	ended     bool
}

func NewFileLanes(token string, now func() time.Time, moved func(int64)) *FileLanes {
	if now == nil {
		now = time.Now
	}
	if moved == nil {
		moved = func(int64) {}
	}
	return &FileLanes{token: token, now: now, moved: moved, changed: make(chan struct{}, 1)}
}

func (s *FileLanes) ServeFile(lane FileLane, path string, digests []string) error {
	if lane.Role != contracts.TunnelLeaseRoleTargetWrite || lane.TargetMemberID == "" || int64(len(digests)) != lane.ChunkCount() {
		return errors.New("a served lane names its target and every chunk digest")
	}
	return s.add(&fileLane{FileLane: lane, path: path, digests: digests,
		manifest: ManifestCommitment(lane.FileSizeBytes, lane.ChunkSizeBytes, digests), ranges: map[int64]contracts.TargetRangeReceipt{}})
}

func (s *FileLanes) ReceiveInto(lane FileLane, sink io.WriterAt) error {
	if lane.Role != contracts.TunnelLeaseRoleSourceRead || lane.TargetMemberID != "" || sink == nil {
		return errors.New("a received lane has a sink and no target")
	}
	return s.add(&fileLane{FileLane: lane, sink: sink, received: map[int64]contracts.SourceRangeReceipt{}, accepting: map[int64]bool{}})
}

func (s *FileLanes) add(lane *fileLane) error {
	target := ""
	if lane.Role == contracts.TunnelLeaseRoleTargetWrite {
		target = lane.TargetMemberID
	}
	switch {
	case lane.TransferID == "" || lane.LaneID == "" || lane.FileSizeBytes <= 0 || lane.ChunkCount() <= 0:
		return errors.New("a file lane names its transfer, lane and file layout")
	case lane.Lease.Protocol != contracts.RoomStorageCapability || lane.Lease.Storage != nil:
		return errors.New("a file lane runs room.transfer.storage.v2 with an agent at its end")
	}
	if err := lane.Lease.Validate(lane.Role, target, s.now().UTC()); err != nil {
		return err
	}
	lane.pathToken = pathToken(lane.Lease)
	if lane.pathToken == "" {
		return errors.New("a file lane's lease has no path token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.lanes {
		if other.pathToken == lane.pathToken || other.LaneID == lane.LaneID {
			return errors.New("each file lane has its own lane id and path token")
		}
	}
	s.lanes = append(s.lanes, lane)
	return nil
}

func (s *FileLanes) Changed() <-chan struct{} { return s.changed }

func (s *FileLanes) States() []FileLaneState {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make([]FileLaneState, 0, len(s.lanes))
	for _, lane := range s.lanes {
		chunks := int64(len(lane.ranges))
		if lane.Role == contracts.TunnelLeaseRoleSourceRead {
			chunks = int64(len(lane.received))
		}
		states = append(states, FileLaneState{LaneID: lane.LaneID, Ended: lane.ended, Final: lane.final, Failure: lane.failure, Chunks: chunks})
	}
	return states
}

func (s *FileLanes) Fail(laneID string, failure contracts.RoomFailure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lane := range s.lanes {
		if lane.LaneID == laneID {
			if lane.failure == nil {
				lane.failure = &failure
			}
			lane.ended = true
			s.signalLocked()
		}
	}
}

func (s *FileLanes) signalLocked() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *FileLanes) ServeHTTP(response http.ResponseWriter, request *http.Request, parts []string) {
	if !secureEqual(bearer(request), s.token) {
		http.Error(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case len(parts) == 3 && parts[0] == "source" && parts[1] == "chunks" && request.Method == http.MethodPost:
		s.acceptSource(response, request, parts[2])
	case len(parts) == 3 && parts[0] == "source" && parts[1] == "failures" && request.Method == http.MethodPost:
		s.acceptSourceFailure(response, request, parts[2])
	case len(parts) == 4 && parts[0] == "targets" && parts[2] == "chunks" && (request.Method == http.MethodGet || request.Method == http.MethodHead):
		s.sendTargetChunk(response, request, parts[1], parts[3])
	case len(parts) == 5 && parts[0] == "targets" && parts[2] == "chunks" && parts[4] == "receipt" && request.Method == http.MethodPost:
		s.acceptTargetReceipt(response, request, parts[1], parts[3])
	case len(parts) == 4 && parts[0] == "targets" && parts[2] == "failures" && request.Method == http.MethodPost:
		s.acceptTargetFailure(response, request, parts[1], parts[3])
	default:
		http.NotFound(response, request)
	}
}

func (s *FileLanes) lane(request *http.Request, role, rawMember, rawIndex string) (*fileLane, int64, error) {
	memberID := ""
	if role == contracts.TunnelLeaseRoleTargetWrite {
		var err error
		if memberID, err = url.PathUnescape(rawMember); err != nil || memberID == "" {
			return nil, 0, errors.New("invalid target member")
		}
	}
	token := request.Header.Get("X-Beam-Path-Token")
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lane := range s.lanes {
		if lane.Role != role || !secureEqual(token, lane.pathToken) || (memberID != "" && lane.TargetMemberID != memberID) {
			continue
		}
		index, err := strconv.ParseInt(rawIndex, 10, 64)
		if err != nil || index < 0 || index >= lane.ChunkCount() {
			return nil, 0, errors.New("invalid chunk")
		}
		if !now.Before(lane.Lease.ExpiresAt) {
			return nil, 0, errors.New("the lane's lease has expired")
		}
		return lane, index, nil
	}
	return nil, 0, errors.New("the lane's path is not authorized")
}

func (s *FileLanes) acceptSource(response http.ResponseWriter, request *http.Request, rawIndex string) {

	response.Header().Set("Connection", "close")
	lane, index, err := s.lane(request, contracts.TunnelLeaseRoleSourceRead, "", rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	offset, length := contracts.ChunkRange(lane.FileSizeBytes, lane.ChunkSizeBytes, index)
	receipt, err := decodeHeader[contracts.SourceRangeReceipt](request.Header.Get("X-Beam-Source-Receipt"))
	if err != nil || receipt.TransferID != lane.TransferID || receipt.LaneID != lane.LaneID || receipt.ChunkIndex != index ||
		receipt.Offset != offset || receipt.Length != length || receipt.LeaseID != lane.Lease.LeaseID ||
		receipt.Verify(lane.Lease.AgentPublicKey, s.now().UTC()) != nil {
		http.Error(response, "invalid signed source receipt", http.StatusBadRequest)
		return
	}
	if request.ContentLength >= 0 && request.ContentLength != length {
		http.Error(response, "the chunk has another length", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	switch {
	case lane.failure != nil:
		s.mu.Unlock()
		http.Error(response, "the lane has failed", http.StatusConflict)
		return
	case lane.received[index].RangeSHA256 != "":
		same := lane.received[index].RangeSHA256 == receipt.RangeSHA256
		s.mu.Unlock()
		if !same {
			http.Error(response, "source retry hash mismatch", http.StatusConflict)
			return
		}
		response.WriteHeader(http.StatusNoContent)
		return
	case lane.accepting[index]:
		s.mu.Unlock()
		http.Error(response, "source chunk is being accepted", http.StatusTooEarly)
		return
	}
	lane.accepting[index] = true
	s.mu.Unlock()
	response.Header().Del("Connection")
	_ = http.NewResponseController(response).SetReadDeadline(time.Now().Add(fileLaneTransferTimeout))
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(io.NewOffsetWriter(lane.sink, offset), digest), io.LimitReader(request.Body, length))
	if copyErr == nil && written == length {
		var extra [1]byte
		if n, _ := request.Body.Read(extra[:]); n > 0 {
			copyErr = errors.New("the chunk is longer than its range")
		}
	}
	s.mu.Lock()
	delete(lane.accepting, index)
	if copyErr != nil || written != length || hex.EncodeToString(digest.Sum(nil)) != receipt.RangeSHA256 {
		s.mu.Unlock()
		http.Error(response, "invalid source chunk", http.StatusBadRequest)
		return
	}
	lane.received[index] = receipt
	if int64(len(lane.received)) == lane.ChunkCount() {
		lane.ended = true
	}
	s.signalLocked()
	s.mu.Unlock()
	s.moved(length)
	response.WriteHeader(http.StatusNoContent)
}

func (s *FileLanes) acceptSourceFailure(response http.ResponseWriter, request *http.Request, rawIndex string) {
	lane, index, err := s.lane(request, contracts.TunnelLeaseRoleSourceRead, "", rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var receipt contracts.SourceFailureReceipt
	if err := decodeJSON(request, &receipt); err != nil || receipt.TransferID != lane.TransferID || receipt.LaneID != lane.LaneID ||
		receipt.ChunkIndex != index || receipt.LeaseID != lane.Lease.LeaseID || receipt.Verify(lane.Lease.AgentPublicKey, s.now().UTC()) != nil {
		http.Error(response, "invalid signed source failure", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if lane.failure == nil {
		lane.failure = &contracts.RoomFailure{Origin: "source_agent", Code: receipt.Code, Retryable: false,
			ChunkIndices: []int64{index}, SourceFailureReceipt: &receipt}
		lane.ended = true
		s.signalLocked()
	}
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func (s *FileLanes) sendTargetChunk(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	lane, index, err := s.lane(request, contracts.TunnelLeaseRoleTargetWrite, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	s.mu.Lock()
	failed := lane.failure != nil
	s.mu.Unlock()
	if failed {
		http.Error(response, "the lane has failed", http.StatusConflict)
		return
	}
	file, err := os.Open(lane.path)
	if err != nil {
		http.Error(response, "the file is unavailable", http.StatusGone)
		return
	}
	defer file.Close()
	offset, length := contracts.ChunkRange(lane.FileSizeBytes, lane.ChunkSizeBytes, index)
	_ = http.NewResponseController(response).SetWriteDeadline(time.Now().Add(fileLaneTransferTimeout))
	response.Header().Set("Content-Type", "application/octet-stream")
	response.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	response.Header().Set("X-Beam-Range-SHA256", lane.digests[index])
	response.Header().Set("X-Beam-Target-Member-ID", lane.TargetMemberID)
	if request.Method == http.MethodHead {
		return
	}
	written, _ := io.Copy(response, io.NewSectionReader(file, offset, length))
	s.moved(written)
}

func (s *FileLanes) acceptTargetReceipt(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	lane, index, err := s.lane(request, contracts.TunnelLeaseRoleTargetWrite, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var value targetResponse
	if err := decodeJSON(request, &value); err != nil {
		http.Error(response, "invalid target receipt", http.StatusBadRequest)
		return
	}
	now := s.now().UTC()
	rangeReceipt, final := value.RangeReceipt, value.FinalReceipt
	if rangeReceipt.TargetMemberID != lane.TargetMemberID || rangeReceipt.TransferID != lane.TransferID ||
		rangeReceipt.LaneID != lane.LaneID || rangeReceipt.ChunkIndex != index || rangeReceipt.RangeSHA256 != lane.digests[index] ||
		rangeReceipt.LeaseID != lane.Lease.LeaseID || rangeReceipt.Verify(lane.Lease.AgentPublicKey, now) != nil {
		http.Error(response, "target receipt does not match delivered bytes", http.StatusBadRequest)
		return
	}

	if final != nil && (final.TransferID != lane.TransferID || final.TargetMemberID != lane.TargetMemberID ||
		final.FileSizeBytes != lane.FileSizeBytes || final.ManifestSHA256 != lane.manifest ||
		final.Verify(lane.Lease.AgentPublicKey, now) != nil) {
		http.Error(response, "final receipt does not match the file", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	lane.ranges[index] = rangeReceipt
	if final != nil && lane.final == nil && lane.failure == nil {
		lane.final, lane.ended = final, true
	}
	s.signalLocked()
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func (s *FileLanes) acceptTargetFailure(response http.ResponseWriter, request *http.Request, rawMember, rawIndex string) {
	lane, index, err := s.lane(request, contracts.TunnelLeaseRoleTargetWrite, rawMember, rawIndex)
	if err != nil {
		http.Error(response, err.Error(), http.StatusForbidden)
		return
	}
	var receipt contracts.TargetFailureReceipt
	if err := decodeJSON(request, &receipt); err != nil || receipt.TransferID != lane.TransferID || receipt.LaneID != lane.LaneID ||
		receipt.ChunkIndex != index || receipt.TargetMemberID != lane.TargetMemberID || receipt.LeaseID != lane.Lease.LeaseID ||
		receipt.Verify(lane.Lease.AgentPublicKey, s.now().UTC()) != nil {
		http.Error(response, "invalid signed target failure", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if lane.failure == nil && lane.final == nil {
		lane.failure = &contracts.RoomFailure{Origin: "target_agent", Code: receipt.Code, Retryable: true,
			TargetMemberID: lane.TargetMemberID, ChunkIndices: []int64{index}, TargetFailureReceipt: &receipt}
		lane.ended = true
		s.signalLocked()
	}
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}

func ChunkDigests(ctx context.Context, path string, size, chunkSize int64) ([]string, error) {
	if size <= 0 || chunkSize <= 0 {
		return nil, errors.New("invalid file layout")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	count := (size + chunkSize - 1) / chunkSize
	digests := make([]string, 0, count)
	for index := range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset, length := contracts.ChunkRange(size, chunkSize, index)
		digest := sha256.New()
		if written, err := io.Copy(digest, io.NewSectionReader(file, offset, length)); err != nil || written != length {
			return nil, fmt.Errorf("hash chunk %d: %d of %d bytes: %v", index, written, length, err)
		}
		digests = append(digests, hex.EncodeToString(digest.Sum(nil)))
	}
	return digests, nil
}

func ManifestCommitment(size, chunkSize int64, digests []string) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "beam:room-file-manifest\x00%d\n", size)
	for index, digest := range digests {
		offset, length := contracts.ChunkRange(size, chunkSize, int64(index))
		_, _ = fmt.Fprintf(hash, "%d\n%d\n%d\n%s\n", index, offset, length, digest)
	}
	return hex.EncodeToString(hash.Sum(nil))
}
