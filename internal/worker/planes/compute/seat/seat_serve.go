package seat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	serveMountMargin = time.Hour

	serveMountMaxLifetime = 24*time.Hour - 5*time.Minute

	serveIdleSeconds = 86_400

	maxServeRequestBytes = modelserve.MaxControlFrameBytes + modelserve.MaxManifestBytes

	serveModelDownloadTimeout = 2 * time.Hour

	serveResumeStartTimeout = 45 * time.Minute

	maxUnixSocketPath = 104
)

var serveOperations = []string{modelserve.OperationStart, modelserve.OperationCall, modelserve.OperationJob,
	modelserve.OperationMediaAttach, modelserve.OperationMediaDetach, modelserve.OperationCancel, modelserve.OperationStop,
	modelserve.OperationStatus}

type seatServe struct {
	host    *seatHost
	serve   runseat.Serve
	mounter serve.ServeMounter

	manager *modelserve.Manager
	store   *serveStore
	server  *http.Server
	socket  string
	ticket  []byte
	expires time.Time

	ctx    context.Context
	cancel context.CancelFunc

	slice *modelserve.StartRequest
	lanes *laneSeat

	head bool

	mu        sync.Mutex
	serviceID string

	serviceClaim func()

	scratch string
	mounted bool

	failed   bool
	stopOnce sync.Once

	media   *serveMediaSlot
	closing bool
	stopped chan struct{}

	mediaWait time.Duration
}

func (s *seatServe) start(ctx context.Context) *seatFailure {
	host := s.host
	slot := host.seat.Slots[0]
	ticketExpiry, err := time.Parse(time.RFC3339Nano, s.serve.Ticket.ExpiresAt)
	if err != nil || !time.Now().Before(ticketExpiry) {
		return failf("lease_expired", false, "the seat's serve ticket has expired")
	}
	s.expires = ticketExpiry
	s.ticket, _ = hex.DecodeString(s.serve.Ticket.SHA256)
	scratch, err := filepath.Abs(host.actions.Config.ScratchRoot)
	if err != nil {
		return failf("sandbox_failed", false, "%v", err)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	s.ctx, s.cancel = serveCtx, cancel
	s.scratch = scratch

	engine, err := ociEngineBinary(host.actions.Config.OCIBinary)
	if err != nil {
		return failf("sandbox_failed", false, "%v", err)
	}

	if len(host.gpuDevices) > 0 {
		if err := computehost.CheckGPUContainerBinary(engine); err != nil {
			return failf("sandbox_failed", false, "%v", err)
		}

		if err := computehost.RemoveGPUContainers(engine, computehost.GPUOwner(host.gpuLocks), host.gpuDevices); err != nil {
			return failf("sandbox_failed", true, "%v", err)
		}
	}
	storeDirectory := filepath.Join(host.directory, "serve-data")
	s.store = &serveStore{directory: storeDirectory, quota: host.spec.Resources.ScratchBytes}
	options := s.managerOptions(scratch, engine)
	slice := sliceSeat(host.seat)
	s.head = headSeat(host.seat)
	if slice || s.head {

		workspace, err := filepath.Abs(host.workspace)
		if err != nil {
			return failf("sandbox_failed", false, "%v", err)
		}
		options.Seat = &modelserve.ServeSeat{SeatID: host.seat.SeatID, Mode: modelserve.SplitHead, Workspace: workspace}
		if slice {
			options.Seat.Mode, options.Seat.KVBudgetMiB = modelserve.SplitSlice, modelserve.KVBudgetMiB(s.serve.Shard.KVBytes)
		}
	}
	s.manager = modelserve.New(options)

	s.manager.HuggingFace().HubOrigins = modelserve.HubOriginsFrom(strings.Join(s.serve.HubOrigins, ","))

	if !s.serve.Granted() {
		cache := host.modelCache(scratch)
		if failure := s.prepareModels(serveCtx, cache, s.manager.HuggingFace(), servedModelSource(s.serve.Model)); failure != nil {
			s.close()
			return failure
		}
		go cache.Evict(context.WithoutCancel(serveCtx))
	}
	if slice {
		return s.startSlice(ctx)
	}
	if s.head {

		if failure := s.attachHeadLanes(ctx); failure != nil {
			s.close()
			return failure
		}
	}

	if failure := s.resumeService(serveCtx); failure != nil {
		s.close()
		return failure
	}

	directory := runseat.ServeSocketDirectory(scratch)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		s.close()
		return failf("sandbox_failed", true, "%v", err)
	}
	digest := sha256.Sum256([]byte(host.seat.AttemptID))
	s.socket = filepath.Join(directory, hex.EncodeToString(digest[:8])+".sock")
	if len(s.socket) >= maxUnixSocketPath {
		s.close()
		return failf("sandbox_failed", false, "the serve socket path %s is too long for a unix socket: use a shorter --action-scratch", s.socket)
	}
	_ = os.Remove(s.socket)
	listener, err := net.Listen("unix", s.socket)
	if err != nil {
		s.close()
		return failf("sandbox_failed", true, "listen on the serve socket: %v", err)
	}
	_ = os.Chmod(s.socket, 0o600)
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(listener) }()

	if failure := s.mount(serveCtx); failure != nil {
		s.close()
		return failure
	}
	go s.renewMount(serveCtx)
	protocol := runcontrol.MemberRunProtocol
	host.markReady(ctx, &protocol)
	what := "serving"
	if s.head {
		what = "serving the split head of"
	}
	host.logf("%s %s@%s (%s) on serve-sessions/v1", what, slot.Package, slot.Version, s.serve.ModelName())
	return nil
}

const serveServiceFile = "serve-service.json"

type servedService struct {
	ServiceID string          `json:"service_id"`
	Predict   json.RawMessage `json:"predict"`
}

func (s *seatServe) recordService(serviceID string, predict json.RawMessage) {
	path := filepath.Join(s.host.directory, serveServiceFile)
	if err := computehost.WriteAtomicJSON(path, servedService{ServiceID: serviceID, Predict: predict}); err != nil {
		log.Printf("run seat %s: save the seat's service: %v", s.host.seat.SeatID, err)
	}
}

func (s *seatServe) forgetServiceRecord() {
	if err := os.Remove(filepath.Join(s.host.directory, serveServiceFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("run seat %s: drop the seat's service record: %v", s.host.seat.SeatID, err)
	}
}

func (s *seatServe) resumeService(ctx context.Context) *seatFailure {
	if !s.host.restored || s.serve.Granted() {
		return nil
	}
	encoded, err := os.ReadFile(filepath.Join(s.host.directory, serveServiceFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return failf("sandbox_failed", true, "read the seat's service: %v", err)
	}
	var record servedService
	if err := json.Unmarshal(encoded, &record); err != nil || record.ServiceID == "" || len(record.Predict) == 0 {
		return failf("sandbox_failed", true, "the record of the seat's service is unreadable")
	}
	body, err := json.Marshal(map[string]any{"serviceId": record.ServiceID, "predict": record.Predict})
	if err != nil {
		return failf("sandbox_failed", true, "%v", err)
	}
	payload, refusal := s.payload(modelserve.OperationStart, body)
	if refusal != nil {
		return failf("sandbox_failed", refusal.Retryable, "start the model service %s again: %s", record.ServiceID, refusal.Message)
	}
	log.Printf("run seat %s: its seat host started again: starting its model service %s again", s.host.seat.SeatID, record.ServiceID)
	ctx, cancel := context.WithTimeout(ctx, serveResumeStartTimeout)
	defer cancel()
	if _, err := s.manager.Execute(ctx, modelserve.OperationStart, payload, modelserve.Authorization{Serve: true}, nil); err != nil {
		return failf("sandbox_failed", true, "start the model service %s again: %v", record.ServiceID, err)
	}
	return nil
}

func (s *seatServe) mount(ctx context.Context) *seatFailure {
	host := s.host
	expiresAt := s.expires
	if limit := time.Now().Add(serveMountMaxLifetime); expiresAt.After(limit) {
		expiresAt = limit
	}
	reply, err := s.mounter.MountServe(ctx, runseat.ServeMount{SeatID: host.seat.SeatID, AttemptID: host.seat.AttemptID,
		Socket: s.socket, TicketSHA256: s.serve.Ticket.SHA256, ExpiresAt: expiresAt})
	if err != nil {
		return failf("sandbox_failed", true, "mount the serve endpoint: %v", err)
	}
	s.mu.Lock()
	s.mounted = true
	s.mu.Unlock()
	host.emit(ctx, runseat.Event{Kind: runseat.EventRuntime, Runtime: &runcontrol.SeatEndpoint{
		Protocol: runcontrol.ServeSessionsProtocol, BaseURL: reply.BaseURL, TLSCertificateSHA256: reply.TLSCertificateSHA256,
		ExpiresAt: reply.ExpiresAt.UTC().Format(time.RFC3339Nano)}}, false)
	return nil
}

func (s *seatServe) renewMount(ctx context.Context) {
	for {
		limit := time.Now().Add(serveMountMaxLifetime)
		if !s.expires.After(limit) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(serveMountMaxLifetime - serveMountMargin):
		}
		if failure := s.mount(ctx); failure != nil {
			log.Printf("run seat %s: %v", s.host.seat.SeatID, failure)
		}
	}
}

func (s *seatServe) handle(ctx context.Context, message runseat.Message) {
	if message.Type == runseat.MessageSeatStreams && s.lanes != nil {

		if s.lanes.apply(ctx, message) && s.slice != nil {
			s.loadSlice()
		}
		return
	}
	if message.Type != runseat.MessageSessionSignal || message.SessionSignal == nil {
		log.Printf("run seat %s: %s ignored by a serve seat", s.host.seat.SeatID, message.Type)
		return
	}

	switch frameType(message.SessionSignal.Frame) {
	case runcontrol.FrameShutdown:
		s.host.setStatus(seatDraining)
		go s.finish(nil)
	case runcontrol.FrameStepClosed, runcontrol.FrameControl:
		if s.lanes != nil && servingEnds(message.SessionSignal.Frame) {
			go s.lanes.end(s.ctx)
		}
	}
}

func servingEnds(frame json.RawMessage) bool {
	var typed struct {
		Type  string `json:"type"`
		Phase string `json:"phase"`
		Kind  string `json:"kind"`
	}
	if json.Unmarshal(frame, &typed) != nil {
		return false
	}
	return (typed.Type == runcontrol.FrameStepClosed && typed.Phase == "round") || (typed.Type == runcontrol.FrameControl && typed.Kind == "stop")
}

func (s *seatServe) stop(_ context.Context, _ runcontrol.SeatStop) { go s.finish(nil) }

func (s *seatServe) kill() { s.close() }

func (s *seatServe) finish(err error) {
	s.close()
	s.host.end(err)
}

func (s *seatServe) close() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		close(s.stoppedLocked())
		s.mu.Unlock()
		if s.manager != nil {

			s.manager.Close()
		}
		s.mu.Lock()
		claim := s.serviceClaim
		s.serviceClaim = nil
		s.mu.Unlock()
		if claim != nil {
			claim()
		}
		if s.lanes != nil {

			ctx, cancel := context.WithTimeout(context.Background(), laneDetachTimeout)
			s.lanes.finish(ctx)
			cancel()
		}
		s.endMediaStream()
		s.mu.Lock()
		mounted := s.mounted
		s.mu.Unlock()
		if mounted {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := s.mounter.UnmountServe(ctx, s.host.seat.SeatID, s.host.seat.AttemptID); err != nil {
				log.Printf("run seat %s: unmount the serve endpoint: %v", s.host.seat.SeatID, err)
			}
			cancel()
		}
		if s.server != nil {
			_ = s.server.Close()
		}
		if s.socket != "" {
			_ = os.Remove(s.socket)
		}
		if s.cancel != nil {
			s.cancel()
		}
	})
}

func frameType(frame json.RawMessage) string {
	var typed struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(frame, &typed)
	return typed.Type
}

func (s *seatServe) fetchProgram(_ context.Context, program modelserve.Program) ([]byte, error) {
	slot := s.host.seat.Slots[0]
	digest, err := computehost.NormalizedSHA256(slot.ArtifactSHA256)
	if err != nil || digest != program.ArtifactSHA256 {
		return nil, errors.New("not the seat's program")
	}
	return os.ReadFile(filepath.Join(s.host.actions.Config.CacheRoot, "sha256", digest, "artifact"))
}
