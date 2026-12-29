package roomtransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	maxReceiptBytes        = 64 << 10
	maxTargets             = 10_000
	protectedChunkOverhead = 1 + 8 + 16
)

type Config struct {
	ListenAddress        string
	AdvertiseURL         string
	StorageListenAddress string
	StorageAdvertiseURL  string
}

type Handler struct {
	config        Config
	storageClient *http.Client
	now           func() time.Time
	serverMu      sync.Mutex
	server        *sharedServer
	storageServer *sharedServer
}

func NewHandler(config Config) *Handler {
	if strings.TrimSpace(config.ListenAddress) == "" {
		config.ListenAddress = "127.0.0.1:0"
	}
	return &Handler{config: config, now: time.Now, storageClient: storageHTTPClient()}
}

func (*Handler) Kind() domain.Kind { return domain.KindRoomTransfer }

func (h *Handler) Validate(spec domain.Spec) error {
	transfer, err := decodeTransfer(spec)
	if err != nil {
		return err
	}
	if contracts.RoomSourceWindow(transfer.FileSizeBytes, transfer.ChunkSizeBytes, spec.Resources.MemoryBytes) == 0 {
		return errors.New("room source buffer exceeds reserved worker memory")
	}
	if _, _, err := net.SplitHostPort(h.config.ListenAddress); err != nil {
		return errors.New("room transfer listen address must be host:port")
	}
	if h.config.AdvertiseURL != "" {
		parsed, err := url.Parse(strings.ReplaceAll(h.config.AdvertiseURL, "{port}", "1"))
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return errors.New("room transfer advertise URL must be absolute")
		}
	}
	if transfer.Protection.Storage() {
		parsed, err := url.Parse(strings.ReplaceAll(h.config.StorageAdvertiseURL, "{port}", "1"))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return errors.New("hybrid room transfers require an HTTPS worker listener")
		}
		if h.config.StorageListenAddress != "" {
			if _, _, err := net.SplitHostPort(h.config.StorageListenAddress); err != nil {
				return errors.New("hybrid worker listen address must be host:port")
			}
		}
	}
	return validateTransfer(transfer, h.now().UTC())
}

func (h *Handler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	transfer, err := decodeTransfer(spec)
	if err != nil {
		return domain.Result{}, err
	}
	if err := h.Validate(spec); err != nil {
		return domain.Result{}, err
	}
	resume := checkpointValue{BatchID: transfer.BatchID, TransferID: transfer.TransferID, LaneID: transfer.LaneID,
		SourceReceipts: map[int64]contracts.SourceRangeReceipt{}, TargetReceipts: map[string]contracts.TargetRangeReceipt{},
		FinalReceipts: map[string]contracts.FinalTargetReceipt{}}
	if _, ok, checkpointErr := workloadcheckpoint.Current(ctx, transfer.SchemaVersion, &resume); checkpointErr != nil {
		return domain.Result{}, checkpointErr
	} else if ok && (resume.BatchID != transfer.BatchID || resume.TransferID != transfer.TransferID || resume.LaneID != transfer.LaneID) {
		return domain.Result{}, errors.New("room transfer checkpoint belongs to another assignment")
	}
	initializeCheckpoint(&resume)
	if err := verifyCheckpoint(transfer, resume, h.now().UTC()); err != nil {
		return domain.Result{}, err
	}

	shared, err := h.sharedServer(transfer.Protection.Storage())
	if err != nil {
		return domain.Result{}, err
	}
	runtimeToken, err := randomToken(32)
	if err != nil {
		return domain.Result{}, err
	}
	sessionID := fmt.Sprintf("%s-%s-%d", transfer.TransferID, transfer.LaneID, transfer.Attempt)
	active := &session{transfer: transfer, token: runtimeToken, now: h.now,
		window: contracts.RoomSourceWindow(transfer.FileSizeBytes, transfer.ChunkSizeBytes, spec.Resources.MemoryBytes),
		chunks: make(map[int64]*chunk), completed: make(map[int64]*completedChunk), reading: make(map[int64]bool),
		targetFailures: make(map[string]contracts.TargetFailureReceipt), observations: maps.Clone(resume.PeerObservations),
		expected: transfer.ChunkStart, changed: make(chan struct{}, 1), closed: make(chan struct{})}
	active.restoreCompleted(resume)
	active.trackLeases()
	if err := shared.add(sessionID, active); err != nil {
		return domain.Result{}, err
	}
	defer shared.remove(sessionID)
	defer close(active.closed)
	expiresAt := transfer.SourceLease.ExpiresAt
	for _, target := range transfer.Targets {
		if target.Lease.ExpiresAt.Before(expiresAt) {
			expiresAt = target.Lease.ExpiresAt
		}
	}
	directRuntime := contracts.DirectRoomTransferRuntime{LaneID: transfer.LaneID, Attempt: transfer.Attempt,
		WorkerID: spec.Identity.WorkerID, Capability: contracts.RoomTransferDirectCapability,
		Transport: "worker_http", BaseURL: strings.TrimRight(shared.baseURL, "/") + "/v1/room-transfers/" + url.PathEscape(sessionID),
		AccessToken: runtimeToken, ExpiresAt: expiresAt}
	if transfer.Protection.Storage() {
		if shared.certificates == nil {
			return domain.Result{}, errors.New("hybrid room assignment requires TLS")
		}
		fingerprint, err := shared.certificates.ForLease(expiresAt)
		if err != nil {
			return domain.Result{}, err
		}
		directRuntime.Capability = contracts.RoomStorageCapability
		directRuntime.Transport = "worker_https"
		directRuntime.TLSCertificateSHA256 = fingerprint
	}
	reportRuntime(ctx, directRuntime)
	active.reportExpiry = func(expiresAt time.Time) {
		next := directRuntime
		next.ExpiresAt = expiresAt
		if next.Capability == contracts.RoomStorageCapability {
			fingerprint, err := shared.certificates.ForLease(expiresAt)
			if err != nil {
				return
			}
			next.TLSCertificateSHA256 = fingerprint
		}
		reportRuntime(ctx, next)
	}

	checkpoints := newLaneCheckpoints(ctx, transfer.SchemaVersion, resume)
	defer checkpoints.close()
	readAhead := transfer.SourceLease.Storage != nil &&
		spec.Resources.MemoryBytes >= contracts.RoomStorageSourceMemoryBytes(transfer.FileSizeBytes, transfer.ChunkSizeBytes)
	var ahead *sourceAhead
	defer func() { ahead.stop() }()
	var bytesProcessed int64
	for chunkIndex := transfer.ChunkStart; chunkIndex <= transfer.ChunkEnd; chunkIndex++ {
		if allTargetsDelivered(resume, transfer.Targets, chunkIndex) {
			continue
		}
		if active.allTargetsFailed() {
			break
		}

		var chunkRoute routeWait
		if transfer.SourceLease.Storage != nil {
			payload, evidence, err := h.sourceChunk(ctx, active, spec.Identity.WorkerID, chunkIndex, ahead, &chunkRoute)
			ahead = nil
			if next, ok := nextUndelivered(resume, transfer, chunkIndex+1); ok && err == nil {
				ahead = h.startSourceAhead(ctx, active, spec.Identity.WorkerID, next, readAhead)
			}
			if err != nil {
				return result(transfer, resume, active.withTargetFailures([]contracts.RoomFailure{{Origin: "storage_provider", Code: storageFailureCode(err), Retryable: storageFailureCode(err) != "room_storage_source_mutated", ChunkIndices: []int64{chunkIndex}, Detail: storageFailureClass(err)}}), bytesProcessed)
			}
			resume.StorageResults[storageResultKey(evidence)] = evidence
			checkpoints.queue(recordStorageResult(evidence))
			active.mu.Lock()
			active.chunks[chunkIndex] = &chunk{payload: payload,
				source: contracts.SourceRangeReceipt{TransferID: transfer.TransferID, LaneID: transfer.LaneID, ChunkIndex: chunkIndex,
					Offset: evidence.Offset, Length: evidence.Length, RangeSHA256: evidence.RangeSHA256},
				targets: make(map[string]contracts.TargetRangeReceipt), finals: make(map[string]contracts.FinalTargetReceipt)}
			active.signalLocked()
			active.mu.Unlock()
		}
		current, waitErr := active.waitForSource(ctx, chunkIndex)
		if waitErr != nil {
			return result(transfer, resume, active.withTargetFailures(sourceFailure(waitErr, chunkIndex)), bytesProcessed)
		}
		if transfer.SourceLease.Storage == nil {
			source := current.source
			resume.SourceReceipts[chunkIndex] = source
			checkpoints.queue(func(value *checkpointValue) { value.SourceReceipts[chunkIndex] = source })
		}
		bytesProcessed += current.source.Length
		read := resume.SourceReads[chunkIndex]
		read.ChunkIndex = chunkIndex
		read.ReadCount++
		read.PayloadBytes += current.source.Length
		read.WireBytes += int64(len(current.payload))
		resume.SourceReads[chunkIndex] = read
		checkpoints.queue(func(value *checkpointValue) { value.SourceReads[chunkIndex] = read })
		failures := h.deliverChunk(ctx, spec.Identity.WorkerID, active, current, chunkIndex, &resume, chunkRoute, checkpoints)
		if err := checkpoints.failure(); err != nil {
			return domain.Result{}, err
		}
		if len(failures) != 0 {
			return result(transfer, resume, active.withTargetFailures(failures), bytesProcessed)
		}
		active.release(chunkIndex)
	}
	return result(transfer, resume, active.withTargetFailures(nil), bytesProcessed)
}

func (h *Handler) PrepareStorageListener() error {
	parsed, err := url.Parse(strings.ReplaceAll(h.config.StorageAdvertiseURL, "{port}", "1"))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("hybrid room transfers require an HTTPS worker listener")
	}
	_, err = h.sharedServer(true)
	return err
}

func (h *Handler) Close() error {
	h.serverMu.Lock()
	defer h.serverMu.Unlock()
	var failures []error
	for _, server := range []*sharedServer{h.server, h.storageServer} {
		if server != nil {
			failures = append(failures, server.http.Close())
		}
	}
	return errors.Join(failures...)
}

func (h *Handler) ExtendLease(spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	transfer, err := decodeTransfer(spec)
	if err != nil {
		return domain.Spec{}, err
	}
	extend := func(lease *contracts.TunnelLease) {
		if expiresAt, ok := extension.LeaseExpiries[lease.LeaseID]; ok && expiresAt.After(lease.ExpiresAt) {
			lease.ExpiresAt = expiresAt.UTC()
		}
	}
	extend(&transfer.SourceLease)
	expiresAt := transfer.SourceLease.ExpiresAt
	for index := range transfer.Targets {
		extend(&transfer.Targets[index].Lease)
		if transfer.Targets[index].Lease.ExpiresAt.Before(expiresAt) {
			expiresAt = transfer.Targets[index].Lease.ExpiresAt
		}
	}
	if extension.AssignmentExpiresAt.Before(expiresAt) {
		expiresAt = extension.AssignmentExpiresAt
	}
	if !expiresAt.After(spec.Lease.AssignmentExpiresAt) {
		return domain.Spec{}, errors.New("room lane lease extension extends no lease of the lane")
	}
	payload, err := json.Marshal(transfer)
	if err != nil {
		return domain.Spec{}, err
	}
	spec.Payload, spec.Lease.AssignmentExpiresAt = payload, expiresAt
	if live := h.session(fmt.Sprintf("%s-%s-%d", transfer.TransferID, transfer.LaneID, transfer.Attempt)); live != nil {
		live.extend(transfer, expiresAt)
	}
	return spec, nil
}

func (h *Handler) session(id string) *session {
	h.serverMu.Lock()
	servers := []*sharedServer{h.server, h.storageServer}
	h.serverMu.Unlock()
	for _, server := range servers {
		if server == nil {
			continue
		}
		server.mu.RLock()
		live := server.sessions[id]
		server.mu.RUnlock()
		if live != nil {
			return live
		}
	}
	return nil
}
