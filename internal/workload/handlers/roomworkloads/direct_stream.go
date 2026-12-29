package roomworkloads

import (
	"context"
	"errors"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	streamFramesContentType = "application/vnd.beam.room-stream-frames.v1"
	streamRecordHeaderBytes = 12
	streamPipelineDepth     = 8
	streamDefaultWait       = 20 * time.Second
	streamMaxWait           = 25 * time.Second
	streamDefaultBatchBytes = 1 << 20
	streamMaxBatchBytes     = 4 << 20
	streamDetailLimit       = 256
	streamRequestBodyLimit  = 4 << 10
	streamBaseHeader        = "X-Beam-Stream-Base-Sequence"
)

const (
	streamOpen   = "open"
	streamEnding = "ending"
	streamEnded  = "ended"
)

type DirectStreamHandler struct {
	server           *DirectServer
	now              func() time.Time
	holdTimeout      time.Duration
	overrunGrace     time.Duration
	progressInterval time.Duration
	checkInterval    time.Duration
	linger           time.Duration
}

func NewDirectStreamHandler(server *DirectServer) *DirectStreamHandler {
	return &DirectStreamHandler{server: server, now: time.Now, holdTimeout: 5 * time.Second, overrunGrace: time.Second,
		progressInterval: 5 * time.Second, checkInterval: 250 * time.Millisecond, linger: 30 * time.Second}
}

func (*DirectStreamHandler) Kind() domain.Kind { return domain.KindRoomStream }

func (h *DirectStreamHandler) Validate(spec domain.Spec) error {
	if spec.Kind != domain.KindRoomStream {
		return errors.New("room workload handler received another kind")
	}
	assignment, err := decodeSpec[contracts.StreamUnitDetails](spec)
	if err != nil {
		return err
	}
	if assignment.Identity.Kind != domain.KindRoomStream {
		return errors.New("room stream assignment carries another kind")
	}
	if err := assignment.Details.Validate(); err != nil {
		return err
	}
	if len(assignment.Targets) > contracts.RoomStreamMaxTargets {
		return errors.New("room.stream allows at most 64 targets")
	}
	seen := make(map[string]struct{}, len(assignment.Targets))
	for _, target := range assignment.Targets {
		if target.MemberID == "" {
			return errors.New("room.stream target is empty")
		}
		if _, duplicate := seen[target.MemberID]; duplicate {
			return errors.New("duplicate room.stream target")
		}
		seen[target.MemberID] = struct{}{}
	}
	return ValidateDirectServerConfig(h.server.config)
}

func (h *DirectStreamHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	if err := h.Validate(spec); err != nil {
		return domain.Result{}, err
	}
	assignment, _ := decodeSpec[contracts.StreamUnitDetails](spec)
	identity := assignment.Identity
	identity.WorkerID = spec.Identity.WorkerID
	baseURL, certificates, err := h.server.ready()
	if err != nil {
		return domain.Result{}, err
	}
	session, err := newStreamSession(h, identity, assignment)
	if err != nil {
		return domain.Result{}, err
	}
	sessionID := directSessionID(identity)
	if err := h.server.registerStream(sessionID, session); err != nil {
		return domain.Result{}, err
	}

	defer func() {
		session.close()
		time.AfterFunc(h.linger, func() { h.server.unregisterStream(sessionID, session) })
	}()
	fingerprint, err := certificates.ForLease(identity.ExpiresAt)
	if err != nil {
		return domain.Result{}, err
	}
	runtime := contracts.RoomStreamRuntime{SchemaVersion: contracts.RoomStreamRuntimeSchema,
		WorkloadID: identity.WorkloadID, UnitID: identity.UnitID, Epoch: identity.Epoch, Attempt: identity.Attempt,
		WorkerID: identity.WorkerID, Capability: contracts.RoomStreamDirectCapability,
		Transport: contracts.RoomWorkerHTTPSTransport, BaseURL: directSessionURL(baseURL, roomStreamsPath, sessionID),
		TLSCertificateSHA256: fingerprint, ExpiresAt: identity.ExpiresAt, SourceAccessToken: session.sourceToken,
		TargetAccessTokens: session.targetTokens}
	if err := runtime.Validate(identity, session.members, h.now().UTC()); err != nil {
		return domain.Result{}, err
	}
	report(ctx, contracts.StreamProgressDetails{Runtime: &runtime})
	return h.run(ctx, session)
}

func (h *DirectStreamHandler) run(ctx context.Context, session *streamSession) (domain.Result, error) {
	ticker := time.NewTicker(h.checkInterval)
	defer ticker.Stop()
	for {
		session.mu.Lock()
		now := h.now()
		session.evaluateLocked(now)
		details, due := session.progressDueLocked(now)
		if session.state == streamEnded {
			final, processed := session.resultLocked(), session.committedBytes
			session.mu.Unlock()
			return result(final, processed), nil
		}
		changed := session.notify
		session.mu.Unlock()
		if due {
			report(ctx, details)
		}
		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return domain.Result{}, ctx.Err()
			}

			session.mu.Lock()
			session.endLocked(contracts.RoomStreamExpired)
			final, processed := session.resultLocked(), session.committedBytes
			session.mu.Unlock()
			return result(final, processed), nil
		case <-changed:
		case <-ticker.C:
		}
	}
}
