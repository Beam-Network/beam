package modelserve

import (
	"context"
	"os"
	"time"
)

const MaxRoomLease = 5 * time.Minute

type serviceLease struct {
	scope string
	until time.Time
}

func (m *Manager) Lease(scope, serviceID string, until time.Time, create bool) (map[string]any, error) {
	if scope == "" {
		return nil, failf(CodeForbidden, false, "only room sessions hold a lease")
	}
	if !serviceIDPattern.MatchString(serviceID) {
		return nil, failf(CodeInputInvalid, false, "serviceId is invalid")
	}
	now := m.now()
	if !until.After(now) || until.After(now.Add(MaxRoomLease+time.Minute)) {
		return nil, failf(CodeInputInvalid, false, "the lease must end within %s", MaxRoomLease)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	svc := m.services[serviceID]
	current, leased := m.leases[serviceID]
	if leased && current.scope != scope {
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", serviceID)
	}
	if svc != nil && svc.scope != scope {
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", serviceID)
	}
	live := svc != nil && (svc.state == "starting" || (svc.state == "ready" && !svc.sessionEnded()))

	pendingStart := svc == nil && leased && current.until.After(now)
	if !create && !live && !pendingStart {
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", serviceID)
	}
	if leased && current.until.After(until) {
		until = current.until
	}
	m.leases[serviceID] = serviceLease{scope: scope, until: until}
	state := "leased"
	if svc != nil {
		state = svc.state
	}
	return map[string]any{"serviceId": serviceID, "state": state, "leaseExpiresAt": until.UTC().Format(time.RFC3339Nano)}, nil
}

func (m *Manager) leasedLocked(scope, serviceID string, now time.Time) bool {
	lease, leased := m.leases[serviceID]
	return leased && lease.scope == scope && lease.until.After(now)
}

func (m *Manager) inScope(scope, serviceID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if svc := m.services[serviceID]; svc != nil {
		return svc.scope == scope
	}
	if lease, leased := m.leases[serviceID]; leased {
		return lease.scope == scope
	}
	return true
}

func (m *Manager) sweepLeases(now time.Time) {
	lapsed := []string{}
	m.mu.Lock()
	for id, lease := range m.leases {
		if lease.until.After(now) {
			continue
		}
		delete(m.leases, id)
		if svc := m.services[id]; svc != nil && svc.scope == lease.scope && (svc.state == "starting" || svc.state == "ready") {
			lapsed = append(lapsed, id)
		}
	}
	m.mu.Unlock()
	for _, id := range lapsed {
		if m.stop(id, "lease_expired", func(svc *service) bool { return !m.leasedLocked(svc.scope, svc.id, m.now()) }) {
			m.mu.Lock()
			if svc := m.services[id]; svc != nil && svc.err == nil {
				svc.err = failf(CodeLeaseExpired, false, "the room session's lease lapsed")
			}
			m.mu.Unlock()
		}
	}
}

func roomStartRefusal(request StartRequest, auth Authorization) error {
	if !auth.Room() {
		return nil
	}
	if request.Model.Source == "agent-store" || (request.Model.Base != nil && request.Model.Base.Source == "agent-store") {
		return failf(CodeForbidden, false, "a room session serves Hugging Face and public Beam Hub models only: this machine's stored models are its organization's")
	}
	if request.HubKey != "" {
		return failf(CodeForbidden, false, "a room session never gets an organization's Beam Hub key: public Beam Hub models only")
	}
	if consent := auth.Consent; consent != nil {
		if !ProgramAllowed(consent.Programs, request.Program.Package) {
			return failf(CodeProgramNotAllowed, false, "this member does not allow %s for room sessions (its allowed programs: beam room serving allow)", request.Program.Package)
		}
		if !contains(consent.Runtimes, request.Runtime) {
			return failf(CodeRuntimeNotAllowed, false, "this member does not allow the %s runtime for room sessions (beam room serving set --runtimes)", request.Runtime)
		}
	}
	return nil
}

func (m *Manager) roomCapRefusalLocked(auth Authorization, memoryMiB int64) error {
	consent := auth.Consent
	if !auth.Room() || consent == nil || (consent.MemoryMiB <= 0 && consent.MaxSessions <= 0) {
		return nil
	}
	sessions, held := 0, int64(0)
	for _, other := range m.services {
		if other.scope != "" && (other.state == "starting" || other.state == "ready") {
			sessions++
			held += other.memoryMiB
		}
	}
	if consent.MaxSessions > 0 && sessions >= consent.MaxSessions {
		return failf(CodeSessionCap, true, "this member runs at most %d room sessions at once and %d are running", consent.MaxSessions, sessions)
	}
	if consent.MemoryMiB > 0 && held+memoryMiB > consent.MemoryMiB {
		return failf(CodeMemoryCap, held > 0 && memoryMiB <= consent.MemoryMiB, "this session needs %d MiB and room sessions may hold %d MiB on this member (%d MiB held)", memoryMiB, consent.MemoryMiB, held)
	}
	return nil
}

func (m *Manager) dataFor(auth Authorization) AgentData {
	if auth.Room() {
		return roomScopeData{}
	}
	return m.data
}

type roomScopeData struct{}

func (roomScopeData) FolderRoot(string) (string, error) { return "", ErrDataNotFound }
func (roomScopeData) OpenDataset(string, int64) (*os.File, DatasetVersion, error) {
	return nil, DatasetVersion{}, ErrDataNotFound
}
func (roomScopeData) KeepDataset(context.Context, string, DatasetVersion, string, string) (DatasetVersion, error) {
	return DatasetVersion{}, ErrDataNotFound
}
