package roomworkloads

import (
	"context"
	"errors"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type DirectNetHandler struct {
	server           *NetServer
	now              func() time.Time
	progressInterval time.Duration

	progressGap   time.Duration
	checkInterval time.Duration
	rate          netRate

	heartbeatTimeout time.Duration
}

func NewDirectNetHandler(server *NetServer) *DirectNetHandler {

	return &DirectNetHandler{server: server, now: time.Now, progressInterval: 5 * time.Second,
		progressGap: time.Second, checkInterval: time.Second, rate: netRate{perSecond: 100_000, burst: 10_000}}
}

func (*DirectNetHandler) Kind() domain.Kind { return domain.KindRoomNet }

func (h *DirectNetHandler) Validate(spec domain.Spec) error {
	if spec.Kind != domain.KindRoomNet {
		return errors.New("room workload handler received another kind")
	}
	assignment, err := decodeSpec[contracts.NetUnitDetails](spec)
	if err != nil {
		return err
	}
	if assignment.Identity.Kind != domain.KindRoomNet {
		return errors.New("room.net assignment carries another kind")
	}
	if err := assignment.Details.Validate(); err != nil {
		return err
	}
	targets := make([]string, 0, len(assignment.Targets))
	for _, target := range assignment.Targets {
		targets = append(targets, target.MemberID)
	}
	if err := contracts.ValidateRoomNetPair(assignment.Identity.SourceMemberID, targets); err != nil {
		return err
	}
	if assignment.Identity.ExpiresAt.After(h.now().Add(contracts.RoomNetMaxLease)) {
		return errors.New("a room.net lease lasts at most one hour")
	}
	return ValidateNetServerConfig(h.server.config)
}

func (h *DirectNetHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	if err := h.Validate(spec); err != nil {
		return domain.Result{}, err
	}
	assignment, _ := decodeSpec[contracts.NetUnitDetails](spec)
	identity := assignment.Identity
	identity.WorkerID = spec.Identity.WorkerID
	address, certificates, err := h.server.ready()
	if err != nil {
		return domain.Result{}, err
	}
	fingerprint, err := certificates.ForLease(identity.ExpiresAt)
	if err != nil {
		return domain.Result{}, err
	}
	target := assignment.Targets[0].MemberID
	session, err := newNetSession(identity.WorkloadID, identity.SourceMemberID, target, h.rate, h.now)
	if err != nil {
		return domain.Result{}, err
	}
	if err := h.server.register(session); err != nil {
		return domain.Result{}, err
	}
	session.start()
	defer h.server.unregister(session)
	defer session.end("lease ended")
	runtime := contracts.RoomNetRuntime{SchemaVersion: contracts.RoomNetRuntimeSchema, WorkloadID: identity.WorkloadID,
		UnitID: identity.UnitID, Epoch: identity.Epoch, Attempt: identity.Attempt, WorkerID: identity.WorkerID,
		Capability: contracts.RoomNetDirectCapability, Transport: contracts.RoomNetQUICTransport, QUICAddress: address,
		ALPN: contracts.RoomNetALPN, TLSCertificateSHA256: fingerprint, MaxDatagramBytes: contracts.RoomNetMaxDatagramBytes,
		ExpiresAt: identity.ExpiresAt, SourceAccessToken: session.tokens[0],
		TargetAccessTokens: []contracts.RoomStreamTargetToken{{TargetMemberID: target, AccessToken: session.tokens[1]}}}
	if err := runtime.Validate(identity, []string{target}, h.now().UTC()); err != nil {
		return domain.Result{}, err
	}
	report(ctx, contracts.NetProgressDetails{Runtime: &runtime})
	heartbeatTimeout := time.Duration(assignment.Details.HeartbeatTimeoutMS) * time.Millisecond
	if h.heartbeatTimeout > 0 {
		heartbeatTimeout = h.heartbeatTimeout
	}
	return h.run(ctx, session, identity.ExpiresAt, heartbeatTimeout)
}

func (h *DirectNetHandler) run(ctx context.Context, session *netSession, expiresAt time.Time, heartbeatTimeout time.Duration) (domain.Result, error) {
	finish := func(reason string) (domain.Result, error) {
		session.end(reason)
		details, processed := session.result(reason)
		return result(details, processed), nil
	}

	lastProgress := h.now()
	nextProgress := lastProgress.Add(h.progressInterval)
	for {
		now := h.now()
		if !now.Before(expiresAt) {
			return finish(contracts.RoomNetExpired)
		}
		if since := session.idleSince(); !since.IsZero() && now.Sub(since) >= heartbeatTimeout {
			return finish(contracts.RoomNetEnded)
		}
		if !now.Before(nextProgress) {
			lastProgress, nextProgress = now, now.Add(h.progressInterval)
			report(ctx, session.progress())
			continue
		}
		wait := h.checkInterval
		if until := nextProgress.Sub(now); until < wait {
			wait = until
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {

				return finish(contracts.RoomNetExpired)
			}
			session.end("relay cancelled")
			return domain.Result{}, ctx.Err()
		case <-session.notify:

			if soon := lastProgress.Add(h.progressGap); soon.Before(nextProgress) {
				nextProgress = soon
			}
		case <-timer.C:
		}
		timer.Stop()
	}
}
