package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomtransfer"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type WorkspaceHandler struct {
	scratchRoot string
	server      host.WorkspaceServer
	storage     *http.Client
	now         func() time.Time
}

const workspaceMaxRuntime = 24 * time.Hour

func NewWorkspaceHandler(scratchRoot string, server host.WorkspaceServer) *WorkspaceHandler {
	return &WorkspaceHandler{scratchRoot: scratchRoot, server: server, storage: roomtransfer.NewStorageClient(), now: time.Now}
}

func (*WorkspaceHandler) Kind() domain.Kind { return domain.KindRunWorkspace }

func (h *WorkspaceHandler) Validate(spec domain.Spec) error {
	_, err := h.decode(spec)
	return err
}

func (h *WorkspaceHandler) decode(spec domain.Spec) (runseat.Workspace, error) {
	var leg runseat.Workspace
	if err := json.Unmarshal(spec.Payload, &leg); err != nil {
		return leg, fmt.Errorf("decode run workspace leg: %w", err)
	}
	if err := leg.Validate(h.now()); err != nil {
		return leg, err
	}
	for _, seat := range leg.Seats {
		if info, err := os.Stat(runseat.WorkspaceDirectory(h.scratchRoot, seat.AttemptID)); err != nil || !info.IsDir() {
			return leg, fmt.Errorf("run seat attempt %s is not on this Worker", seat.AttemptID)
		}
	}
	if (leg.Peer == runseat.WorkspacePeerWorkers || leg.Peer == runseat.WorkspacePeerAgents || leg.Peer == runseat.WorkspacePeerAgent) && h.server == nil {
		return leg, errors.New("this Worker has no TLS data listener to serve a workspace leg's peers")
	}
	return leg, nil
}

type workspacePart struct {
	leg      runseat.Workspace
	workerID string
	root     string
	moved    atomic.Int64
	mu       sync.Mutex
	held     *runcontrol.ArtifactDigest
	runtime  string
	receipts []runseat.Receipt

	storage []contracts.StorageRangeResult
}

func (p *workspacePart) workspace(seat runseat.WorkspaceSeat) string {
	return runseat.WorkspaceDirectory(p.root, seat.AttemptID)
}

func (p *workspacePart) artifacts(seat runseat.WorkspaceSeat) string {
	return filepath.Join(p.workspace(seat), "artifacts")
}

func (h *WorkspaceHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	leg, err := h.decode(spec)
	if err != nil {
		return domain.Result{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, leg.ExpiresAt)
	defer cancel()
	part := &workspacePart{leg: leg, workerID: spec.Identity.WorkerID, root: h.scratchRoot}
	reporting, stopReporting := context.WithCancel(ctx)
	reported := make(chan struct{})
	go func() { defer close(reported); part.report(reporting) }()
	var outcome runseat.WorkspaceOutcome
	var failure *runseat.WorkspaceFailure
	switch leg.Peer {
	case runseat.WorkspacePeerWorkers:
		failure = h.serve(ctx, part)
	case runseat.WorkspacePeerReport:
		_, failure = part.hold(ctx)
	case runseat.WorkspacePeerWorker:
		failure = h.pull(ctx, part)
	case runseat.WorkspacePeerStorage:
		failure = h.storageLeg(ctx, part)
	case runseat.WorkspacePeerAgents, runseat.WorkspacePeerAgent:
		failure = h.lanes(ctx, part)
	}
	stopReporting()
	<-reported
	part.mu.Lock()
	outcome.Artifact, outcome.Receipts, outcome.Bytes = part.held, part.receipts, part.moved.Load()
	outcome.StorageResults = part.storage
	part.mu.Unlock()
	if failure != nil && ctx.Err() != nil && failure.Code != "artifact_digest_mismatch" {

		code := "expired"
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = "cancelled"
		}
		failure = &runseat.WorkspaceFailure{Code: code, Retryable: true, Detail: failure.Detail}
	}
	outcome.Failure = failure
	encoded, _ := json.Marshal(outcome)
	result := domain.Result{BytesProcessed: outcome.Bytes, Outputs: map[string]string{runseat.WorkspaceResultOutcome: string(encoded)}}
	if failure != nil {
		return result, fmt.Errorf("run workspace leg %s: %s: %s", leg.WorkloadID, failure.Code, failure.Detail)
	}
	return result, nil
}

func (p *workspacePart) report(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		outputs := map[string]string{}
		p.mu.Lock()
		if p.held != nil {
			encoded, _ := json.Marshal(p.held)
			outputs[runseat.WorkspaceProgressHeld] = string(encoded)
		}
		if p.runtime != "" {
			outputs[runseat.WorkspaceProgressRuntime] = p.runtime
		}
		if len(p.receipts) > 0 {
			encoded, _ := json.Marshal(p.receipts)
			outputs[runseat.WorkspaceProgressReceipts] = string(encoded)
		}
		if len(p.storage) > 0 {
			encoded, _ := json.Marshal(p.storage)
			outputs[runseat.WorkspaceProgressStorage] = string(encoded)
		}
		p.mu.Unlock()
		if len(outputs) > 0 {
			workloadprogress.Report(ctx, outputs)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func legFailure(code string, retryable bool, format string, args ...any) *runseat.WorkspaceFailure {
	return &runseat.WorkspaceFailure{Code: code, Retryable: retryable, Detail: host.TruncateDetail(fmt.Sprintf(format, args...))}
}

func (p *workspacePart) hold(ctx context.Context) (string, *runseat.WorkspaceFailure) {
	seat, artifact := p.leg.Seats[0], p.leg.Artifact
	path := filepath.Join(p.artifacts(seat), artifact.SHA256)
	for {
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() || info.Size() != artifact.SizeBytes {
				return "", legFailure("artifact_digest_mismatch", false, "seat %s holds %s with %d bytes, not %d", seat.SeatID, artifact.SHA256, info.Size(), artifact.SizeBytes)
			}
			p.mu.Lock()
			p.held = &artifact
			p.mu.Unlock()
			return path, nil
		}
		if _, err := os.Stat(p.workspace(seat)); err != nil {
			return "", legFailure("artifact_unavailable", false, "seat %s ended", seat.SeatID)
		}
		select {
		case <-ctx.Done():
			return "", legFailure("artifact_unavailable", true, "seat %s does not hold %s", seat.SeatID, artifact.SHA256)
		case <-time.After(host.SeatInboxInterval):
		}
	}
}

type receiving struct {
	part   *workspacePart
	seats  []runseat.WorkspaceSeat
	file   *os.File
	hash   hash.Hash
	size   int64
	ranges bool
}

func (p *workspacePart) receiving() (*receiving, *runseat.WorkspaceFailure) {
	return p.receivingInto(p.leg.Seats, false)
}

func (p *workspacePart) receivingInto(seats []runseat.WorkspaceSeat, ranges bool) (*receiving, *runseat.WorkspaceFailure) {
	directory := p.artifacts(seats[0])
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, legFailure("artifact_unavailable", true, "%v", err)
	}
	file, err := os.CreateTemp(directory, ".workspace-*")
	if err != nil {
		return nil, legFailure("artifact_unavailable", true, "%v", err)
	}
	return &receiving{part: p, seats: seats, file: file, hash: sha256.New(), ranges: ranges}, nil
}

func (r *receiving) Write(data []byte) (int, error) {
	if r.size+int64(len(data)) > r.part.leg.Artifact.SizeBytes {
		return 0, errors.New("more bytes than the artifact's size")
	}
	written, err := r.file.Write(data)
	r.hash.Write(data[:written])
	r.size += int64(written)
	r.part.moved.Add(int64(written))
	return written, err
}

func (r *receiving) WriteAt(data []byte, offset int64) (int, error) {
	if offset < 0 || offset+int64(len(data)) > r.part.leg.Artifact.SizeBytes {
		return 0, errors.New("a range beyond the artifact's size")
	}
	written, err := r.file.WriteAt(data, offset)
	r.part.moved.Add(int64(written))
	return written, err
}

func (r *receiving) discard() {
	name := r.file.Name()
	_ = r.file.Close()
	_ = os.Remove(name)
}

func (r *receiving) keep(fromSeat string, started time.Time) *runseat.WorkspaceFailure {
	defer r.discard()
	leg := r.part.leg
	digest := hex.EncodeToString(r.hash.Sum(nil))
	if r.ranges {
		if _, err := r.file.Seek(0, io.SeekStart); err != nil {
			return legFailure("artifact_unavailable", true, "%v", err)
		}
		whole := sha256.New()
		size, err := io.Copy(whole, r.file)
		if err != nil {
			return legFailure("artifact_unavailable", true, "%v", err)
		}
		r.size, digest = size, hex.EncodeToString(whole.Sum(nil))
	}
	if r.size != leg.Artifact.SizeBytes || digest != leg.Artifact.SHA256 {
		return legFailure("artifact_digest_mismatch", true, "received %d bytes with sha256 %s, not %d bytes of %s", r.size, digest, leg.Artifact.SizeBytes, leg.Artifact.SHA256)
	}
	if err := r.file.Sync(); err != nil {
		return legFailure("artifact_unavailable", true, "%v", err)
	}
	if err := r.file.Chmod(0o444); err != nil {
		return legFailure("artifact_unavailable", true, "%v", err)
	}
	first := filepath.Join(r.part.artifacts(r.seats[0]), digest)
	if _, err := os.Stat(first); err != nil {
		if err := os.Rename(r.file.Name(), first); err != nil {
			return legFailure("artifact_unavailable", true, "%v", err)
		}
	}
	artifact := leg.Artifact
	r.part.mu.Lock()
	r.part.held = &artifact
	r.part.mu.Unlock()
	for _, seat := range r.seats {
		held := filepath.Join(r.part.artifacts(seat), digest)
		if err := placeCopy(first, held, digest, r.size); err != nil {
			return legFailure("artifact_unavailable", true, "seat %s: %v", seat.SeatID, err)
		}
		if seat.Path != "" {
			placed, err := host.SafeJoin(r.part.workspace(seat), seat.Path)
			if err != nil {
				return legFailure("artifact_unavailable", false, "seat %s: place %s: %v", seat.SeatID, seat.Path, err)
			}
			if err := placeCopy(held, placed, digest, r.size); err != nil {
				return legFailure("artifact_unavailable", true, "seat %s: place %s: %v", seat.SeatID, seat.Path, err)
			}
		}
		r.part.mu.Lock()
		r.part.receipts = append(r.part.receipts, runseat.Receipt{FromSeat: fromSeat, ToSeat: seat.SeatID, SHA256: digest,
			SizeBytes: r.size, DurationMS: time.Since(started).Milliseconds()})
		r.part.mu.Unlock()
	}
	return nil
}

func placeCopy(source, target, digest string, size int64) error {
	if source == target {
		return nil
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode().IsRegular() && info.Size() == size && host.VerifyFileSHA256(target, digest) == nil {
			return nil
		}
		if err := os.Remove(target); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if os.Link(source, target) == nil {
		return nil
	}
	return host.CopyFile(source, target)
}

func (h *WorkspaceHandler) serve(ctx context.Context, p *workspacePart) *runseat.WorkspaceFailure {
	leg := p.leg
	source, failure := p.hold(ctx)
	if failure != nil {
		return failure
	}
	token, err := workspaceToken()
	if err != nil {
		return legFailure("artifact_unavailable", true, "%v", err)
	}
	expiresAt := leg.ExpiresAt
	if limit := h.now().Add(workspaceMaxRuntime); expiresAt.After(limit) {
		expiresAt = limit
	}
	serve := func(response http.ResponseWriter, request *http.Request, parts []string) {
		if subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")), []byte(token)) != 1 {
			http.Error(response, "unauthorized", http.StatusUnauthorized)
			return
		}
		if len(parts) != 0 {
			http.NotFound(response, request)
			return
		}
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		file, err := os.Open(source)
		if err != nil {
			http.Error(response, "the artifact is unavailable", http.StatusGone)
			return
		}
		defer file.Close()

		_ = http.NewResponseController(response).SetWriteDeadline(expiresAt)
		response.Header().Set("Content-Type", host.Fallback(leg.Artifact.MediaType, "application/octet-stream"))
		response.Header().Set("X-Beam-Artifact-SHA256", leg.Artifact.SHA256)
		http.ServeContent(&countingWriter{ResponseWriter: response, part: p}, request, "", time.Time{}, file)
	}
	baseURL, fingerprint, unmount, err := h.server.Mount(runseat.WorkspaceMountPath, leg.TransferID, expiresAt, serve)
	if err != nil {
		return legFailure("artifact_unavailable", true, "serve the read: %v", err)
	}
	defer unmount()
	runtime, _ := json.Marshal(runseat.WorkspaceRuntime{SchemaVersion: runseat.WorkspaceRuntimeSchema,
		WorkloadID: leg.WorkloadID, UnitID: leg.UnitID, Attempt: leg.Attempt, WorkerID: p.workerID,
		Capability: runseat.WorkspaceKind, Transport: contracts.RoomWorkerHTTPSTransport,
		BaseURL: baseURL, TLSCertificateSHA256: fingerprint, ExpiresAt: expiresAt.UTC(), AccessToken: token, Artifact: leg.Artifact,
		LaneIDs: []string{}})
	p.mu.Lock()
	p.runtime = string(runtime)
	p.mu.Unlock()
	<-ctx.Done()
	return nil
}

type countingWriter struct {
	http.ResponseWriter
	part *workspacePart
}

func (w *countingWriter) Write(data []byte) (int, error) {
	written, err := w.ResponseWriter.Write(data)
	w.part.moved.Add(int64(written))
	return written, err
}

func workspaceToken() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func WorkspaceURL(baseURL, transferID string) string {
	return strings.TrimRight(baseURL, "/") + "/v1/" + runseat.WorkspaceMountPath + "/" + url.PathEscape(transferID)
}

func (h *WorkspaceHandler) pull(ctx context.Context, p *workspacePart) *runseat.WorkspaceFailure {
	leg, source := p.leg, p.leg.Source
	started := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, WorkspaceURL(source.BaseURL, leg.TransferID), nil)
	if err != nil {
		return legFailure("peer_unavailable", false, "invalid source request")
	}
	request.Header.Set("Authorization", "Bearer "+source.AccessToken)
	response, err := pinnedClient(source.TLSCertificateSHA256).Do(request)
	if err != nil {
		return legFailure("peer_unavailable", true, "the source Worker did not serve the artifact")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || (response.ContentLength >= 0 && response.ContentLength != leg.Artifact.SizeBytes) {
		return legFailure("peer_unavailable", true, "the source Worker answered HTTP %d with %d bytes", response.StatusCode, response.ContentLength)
	}
	sink, failure := p.receiving()
	if failure != nil {
		return failure
	}
	if _, err := io.Copy(sink, response.Body); err != nil {
		sink.discard()
		return legFailure("peer_unavailable", true, "receive the artifact: %v", err)
	}
	return sink.keep(source.SeatID, started)
}

func pinnedClient(fingerprint string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13, ServerName: workertls.ServerName(fingerprint),

		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("the Worker sent no certificate")
			}
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(digest[:])), []byte(fingerprint)) != 1 {
				return errors.New("the Worker certificate does not match its pinned fingerprint")
			}
			return nil
		}}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("workspace sources do not redirect")
	}}
}

func (h *WorkspaceHandler) storageLeg(ctx context.Context, p *workspacePart) *runseat.WorkspaceFailure {
	leg, lane := p.leg, p.leg.Lanes[0]
	transfer := roomtransfer.StorageLeg{TransferID: leg.TransferID, LaneID: lane.LaneID, Attempt: lane.Attempt,
		WorkerID: p.workerID, FileSizeBytes: leg.Artifact.SizeBytes, ChunkSizeBytes: lane.ChunkSizeBytes, Lease: lane.Lease}
	ctx, cancel := context.WithDeadline(ctx, lane.Lease.ExpiresAt)
	defer cancel()
	storageFailure := func(err error, index int64) *runseat.WorkspaceFailure {
		code, class := roomtransfer.StorageFailure(err)
		return legFailure(code, code != "room_storage_source_mutated", "chunk %d: %s", index, class)
	}
	record := func(result contracts.StorageRangeResult) {
		p.mu.Lock()
		p.storage = append(p.storage, result)
		p.mu.Unlock()
	}
	if lane.Role == contracts.TunnelLeaseRoleTargetWrite {
		source, failure := p.hold(ctx)
		if failure != nil {
			return failure
		}
		file, err := os.Open(source)
		if err != nil {
			return legFailure("artifact_unavailable", true, "%v", err)
		}
		defer file.Close()
		for index := range transfer.ChunkCount() {
			offset, length := transfer.Range(index)
			payload := make([]byte, length)
			if _, err := file.ReadAt(payload, offset); err != nil {
				return legFailure("artifact_unavailable", true, "read chunk %d: %v", index, err)
			}
			result, err := roomtransfer.WriteStorageRange(ctx, h.storage, transfer, index, payload, h.now)
			if err != nil {
				return storageFailure(err, index)
			}
			p.moved.Add(length)
			record(result)
		}
		return nil
	}
	started := time.Now()
	sink, failure := p.receivingInto(leg.Seats, true)
	if failure != nil {
		return failure
	}
	for index := range transfer.ChunkCount() {
		offset, _ := transfer.Range(index)
		payload, result, err := roomtransfer.ReadStorageRange(ctx, h.storage, transfer, index, h.now)
		if err != nil {
			sink.discard()
			return storageFailure(err, index)
		}
		if _, err := sink.WriteAt(payload, offset); err != nil {
			sink.discard()
			return legFailure("artifact_unavailable", true, "write chunk %d: %v", index, err)
		}
		record(result)
	}
	return sink.keep(runseat.StorageSourceSeat, started)
}
