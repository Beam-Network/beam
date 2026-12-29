package node

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	deliverTimeout = 10 * time.Second

	outboundQueue = 1024

	inboxQueue = 1024

	creditBatch = 32

	topologyKeep = 2 * time.Minute
	topologyMax  = 256
)

const mediaPlaneName = "media"

var ErrMediaPlaneNotReady error = notReadyError{plane: mediaPlaneName}

type MediaPlane struct {
	workloads *Workloads

	out chan wcp.MediaControl

	deliverMu sync.Mutex

	mu sync.Mutex

	capacity   *mediacontracts.WorkerCapacity
	capacityOf *planeapi.Session
	topology   map[string]keptTopology

	creditOf          *planeapi.Session
	granted, received int
	creditNeeded      chan struct{}
	inbox             []wcp.MediaControl
	inboxed           chan struct{}
	now               func() time.Time
}

type keptTopology struct {
	message wcp.MediaControl
	at      time.Time
}

func NewMediaPlane() *MediaPlane {
	workloads := NewWorkloads(mediaPlaneName)
	m := &MediaPlane{workloads: workloads, out: make(chan wcp.MediaControl, outboundQueue),
		topology:     map[string]keptTopology{},
		creditNeeded: make(chan struct{}, 1), inboxed: make(chan struct{}, 1), now: time.Now}
	go m.credit()
	go m.deliver()
	return m
}

var (
	_ wcp.MediaBinder = (*MediaPlane)(nil)
	_ Face            = (*MediaPlane)(nil)
	_ interface {
		Kind() domain.Kind
		Validate(domain.Spec) error
		Execute(context.Context, domain.Spec) (domain.Result, error)
	} = (*MediaPlane)(nil)
)

func (m *MediaPlane) Hooks() planeapi.SessionHooks {
	return planeapi.SessionHooks{
		Media: func(session *planeapi.Session, message wcp.MediaControl) {
			select {
			case m.out <- message:
			default:

				log.Printf("media plane: drop media %s for the Orchestrator: the queue is full", message.Type)
			}
			m.mu.Lock()
			if session == m.creditOf {
				m.received++
			}
			m.mu.Unlock()
		},
		Capacity: func(session *planeapi.Session, capacity *mediacontracts.WorkerCapacity) {
			m.mu.Lock()
			m.capacity, m.capacityOf = capacity, session
			m.mu.Unlock()
		},
	}
}

func signal(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

const creditInterval = 100 * time.Millisecond

func (m *MediaPlane) credit() {
	ticker := time.NewTicker(creditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-m.creditNeeded:
		}
		session := m.workloads.Current()
		m.mu.Lock()
		grant := 0
		if session != nil {
			if m.creditOf != session {
				m.creditOf, m.granted, m.received = session, 0, 0
			}
			outstanding := m.granted - m.received
			room := cap(m.out) - len(m.out) - outstanding
			if room >= creditBatch || (room > 0 && outstanding == 0) {
				grant = room
				m.granted += room
			}
		}
		m.mu.Unlock()
		if grant > 0 {
			if err := session.Grant(grant); err != nil {

				m.mu.Lock()
				if m.creditOf == session {
					m.granted -= grant
				}
				m.mu.Unlock()
			}
		}
	}
}

func (m *MediaPlane) Attach(session *planeapi.Session) {
	m.deliverMu.Lock()
	defer m.deliverMu.Unlock()
	for _, message := range m.replayable() {
		ctx, cancel := context.WithTimeout(context.Background(), deliverTimeout)
		if err := session.DeliverMedia(ctx, message); err != nil {
			log.Printf("media plane: replay a topology update: %v", err)
		}
		cancel()
	}
	m.workloads.Attach(session)
	signal(m.creditNeeded)
}

func (m *MediaPlane) Detach(session *planeapi.Session) {
	m.mu.Lock()
	if m.capacityOf == session {
		m.capacity, m.capacityOf = nil, nil
	}
	m.mu.Unlock()
	m.workloads.Detach(session)
}

func (m *MediaPlane) PlaneChanged(change planes.Change) { m.workloads.PlaneChanged(change) }

func (m *MediaPlane) current() *planeapi.Session { return m.workloads.Current() }

func (m *MediaPlane) Kind() domain.Kind { return domain.KindRoomMedia }

func (m *MediaPlane) Validate(spec domain.Spec) error { return m.workloads.Validate(spec) }

func (m *MediaPlane) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	return m.workloads.Execute(ctx, spec)
}

func (m *MediaPlane) Capacity() *mediacontracts.WorkerCapacity {
	session := m.current()
	if session == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.capacityOf != session {
		return nil
	}
	return m.capacity
}

func (m *MediaPlane) Outbound() <-chan wcp.MediaControl { return m.out }

func (m *MediaPlane) Deliver(message wcp.MediaControl) error {
	if message.Type == mediacontracts.TopologyUpdateType {
		m.keep(message)
	}
	if m.current() == nil {
		return ErrMediaPlaneNotReady
	}
	m.mu.Lock()
	full := len(m.inbox) >= inboxQueue
	if !full {
		m.inbox = append(m.inbox, message)
	}
	m.mu.Unlock()
	if full {
		return errors.New("media plane: the media control queue is full")
	}
	signal(m.inboxed)
	return nil
}

func (m *MediaPlane) deliver() {
	for {
		m.mu.Lock()
		var message wcp.MediaControl
		ok := len(m.inbox) > 0
		if ok {
			message = m.inbox[0]
			m.inbox = m.inbox[1:]
		}
		m.mu.Unlock()
		if !ok {
			<-m.inboxed
			continue
		}
		m.deliverMu.Lock()
		if session := m.current(); session != nil {
			ctx, cancel := context.WithTimeout(context.Background(), deliverTimeout)
			if err := session.DeliverMedia(ctx, message); err != nil {
				log.Printf("media plane: media %s not delivered: %v", message.Type, err)
			}
			cancel()
		} else if message.Type != mediacontracts.TopologyUpdateType {

			log.Printf("media plane: media %s not delivered: %v", message.Type, ErrMediaPlaneNotReady)
		}
		m.deliverMu.Unlock()
	}
}

func (m *MediaPlane) keep(message wcp.MediaControl) {
	var header struct {
		WorkloadID string `json:"workload_id"`
	}
	if json.Unmarshal(message.Payload, &header) != nil || header.WorkloadID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if _, ok := m.topology[header.WorkloadID]; !ok && len(m.topology) >= topologyMax {
		oldestID, oldest := "", m.now()
		for id, kept := range m.topology {
			if kept.at.Before(oldest) {
				oldestID, oldest = id, kept.at
			}
		}
		delete(m.topology, oldestID)
	}
	m.topology[header.WorkloadID] = keptTopology{message: message, at: m.now()}
}

func (m *MediaPlane) replayable() []wcp.MediaControl {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	messages := make([]wcp.MediaControl, 0, len(m.topology))
	for _, kept := range m.topology {
		messages = append(messages, kept.message)
	}
	return messages
}

func (m *MediaPlane) pruneLocked() {
	cutoff := m.now().Add(-topologyKeep)
	for id, kept := range m.topology {
		if !m.workloads.Running(id) && kept.at.Before(cutoff) {
			delete(m.topology, id)
		}
	}
}
