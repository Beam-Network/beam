package node

import (
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type TransferPlane struct {
	*Workloads

	mu      sync.Mutex
	session *planeapi.Session
	links   map[string]*relayLink
	next    uint64

	seen map[string]time.Time
	now  func() time.Time
}

var _ Face = (*TransferPlane)(nil)

func NewTransferPlane(name string) *TransferPlane {
	return &TransferPlane{Workloads: NewWorkloads(name), links: map[string]*relayLink{}, seen: map[string]time.Time{}, now: time.Now}
}

func (t *TransferPlane) Hooks() planeapi.SessionHooks {
	return planeapi.SessionHooks{Relay: t.fromPlane}
}

func (t *TransferPlane) Attach(session *planeapi.Session) {
	t.mu.Lock()
	t.session = session
	for _, link := range t.links {
		_ = session.Relay(planeapi.RelayMessage{Link: link.id, Op: planeapi.RelayBind, Hotkey: link.hotkey})
	}
	t.mu.Unlock()
	t.Workloads.Attach(session)
}

func (t *TransferPlane) Detach(session *planeapi.Session) {
	t.mu.Lock()
	if t.session == session {
		t.session = nil
		for _, link := range t.links {
			link.lost()
		}
	}
	t.mu.Unlock()
	t.Workloads.Detach(session)
}

func (t *TransferPlane) PlaneChanged(change planes.Change) { t.Workloads.PlaneChanged(change) }

func (t *TransferPlane) Bind(hotkey string, emitter wcp.StorageProbeRelayEmitter) wcp.StorageProbeRelaySession {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.next++
	link := &relayLink{plane: t, id: strconv.FormatUint(t.next, 10), hotkey: hotkey, emitter: emitter,
		open: map[string]bool{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	t.links[link.id] = link
	go link.write()
	if t.session != nil {
		_ = t.session.Relay(planeapi.RelayMessage{Link: link.id, Op: planeapi.RelayBind, Hotkey: hotkey})
	}
	return link
}

func (t *TransferPlane) fromPlane(session *planeapi.Session, message planeapi.RelayMessage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	link := t.links[message.Link]
	if link == nil || t.session != session {
		return
	}
	switch message.Op {
	case planeapi.RelayOpened:
		if message.Opened != nil && link.open[message.Opened.RelayID] {
			link.queue = append(link.queue, message)
		}
	case planeapi.RelayData:
		if message.Data != nil && link.open[message.Data.RelayID] {
			link.queue = append(link.queue, message)
		}
	case planeapi.RelayClose:

		if message.Close == nil || !link.open[message.Close.RelayID] {
			return
		}
		delete(link.open, message.Close.RelayID)
		link.queue = append(link.queue, message)
	default:
		log.Printf("transfer plane: unexpected relay message %q", message.Op)
		return
	}
	link.signal()
}

func (t *TransferPlane) replayKeys(open contracts.StorageProbeRelayOpen) ([]string, time.Time) {
	now := t.now()
	longest := now.Add(contracts.StorageProbeRelayMaxTTL + contracts.StorageProbeRelayClockSkew)
	keys := []string{"relay:" + open.RelayID}
	intent, err := contracts.ParseStorageProbeRelayIntent(open.Intent)
	if err != nil {
		return keys, now.Add(contracts.StorageProbeRelayClockSkew)
	}
	if intent.Nonce != "" {
		keys = append(keys, "nonce:"+intent.Nonce)
	}
	if intent.RelayID != "" && intent.RelayID != open.RelayID {
		keys = append(keys, "relay:"+intent.RelayID)
	}
	_, expires, err := intent.Window()
	if err != nil || expires.After(longest) {
		expires = longest
	}
	return keys, expires
}

func (t *TransferPlane) seenLocked(keys []string) bool {
	now := t.now()
	for key, until := range t.seen {
		if !now.Before(until) {
			delete(t.seen, key)
		}
	}
	for _, key := range keys {
		if _, ok := t.seen[key]; ok {
			return true
		}
	}
	return false
}

func (t *TransferPlane) postLocked(message planeapi.RelayMessage) bool {
	if t.session == nil || t.Current() == nil {
		return false
	}
	return t.session.Relay(message) == nil
}

type relayLink struct {
	plane   *TransferPlane
	id      string
	hotkey  string
	emitter wcp.StorageProbeRelayEmitter

	open   map[string]bool
	queue  []planeapi.RelayMessage
	closed bool

	wake chan struct{}
	done chan struct{}
}

var _ wcp.StorageProbeRelaySession = (*relayLink)(nil)

func (l *relayLink) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *relayLink) lost() {
	for relayID := range l.open {
		l.queue = append(l.queue, planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayClose,
			Close: &contracts.StorageProbeRelayClose{RelayID: relayID, Reason: contracts.StorageProbeRelayWorkerUnavailable}})
	}
	clear(l.open)
	l.signal()
}

func (l *relayLink) Open(open contracts.StorageProbeRelayOpen) {
	l.plane.mu.Lock()
	defer l.plane.mu.Unlock()
	if l.closed || !contracts.ValidStorageProbeRelayID(open.RelayID) {
		return
	}

	keys, expires := l.plane.replayKeys(open)
	if l.open[open.RelayID] || l.plane.seenLocked(keys) {
		l.refuseLocked(open.RelayID, contracts.StorageProbeRelayIntentReplayed)
		return
	}
	if !l.plane.postLocked(planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayOpen, Open: &open}) {
		l.refuseLocked(open.RelayID, contracts.StorageProbeRelayWorkerUnavailable)
		return
	}
	for _, key := range keys {
		l.plane.seen[key] = expires
	}
	l.open[open.RelayID] = true
}

func (l *relayLink) refuseLocked(relayID, reason string) {
	l.queue = append(l.queue, planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayClose,
		Close: &contracts.StorageProbeRelayClose{RelayID: relayID, Reason: reason}})
	l.signal()
}

func (l *relayLink) Data(frame contracts.StorageProbeRelayData) {
	l.plane.mu.Lock()
	defer l.plane.mu.Unlock()
	if l.closed || !l.open[frame.RelayID] {
		return
	}
	_ = l.plane.postLocked(planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayData, Data: &frame})
}

func (l *relayLink) Close(request contracts.StorageProbeRelayClose) {
	l.plane.mu.Lock()
	defer l.plane.mu.Unlock()
	if l.closed || !l.open[request.RelayID] {
		return
	}
	delete(l.open, request.RelayID)
	_ = l.plane.postLocked(planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayClose, Close: &request})
}

func (l *relayLink) CloseAll() {
	l.plane.mu.Lock()
	if l.closed {
		l.plane.mu.Unlock()
		return
	}
	l.closed = true
	clear(l.open)
	l.queue = nil
	delete(l.plane.links, l.id)
	_ = l.plane.postLocked(planeapi.RelayMessage{Link: l.id, Op: planeapi.RelayUnbind})
	l.plane.mu.Unlock()
	close(l.done)
}

func (l *relayLink) write() {
	for {
		l.plane.mu.Lock()
		var message planeapi.RelayMessage
		ok := !l.closed && len(l.queue) > 0
		if ok {
			message = l.queue[0]
			l.queue = l.queue[1:]
		}
		l.plane.mu.Unlock()
		if !ok {
			select {
			case <-l.wake:
				continue
			case <-l.done:
				return
			}
		}
		var err error
		switch message.Op {
		case planeapi.RelayOpened:
			err = l.emitter.Opened(*message.Opened)
		case planeapi.RelayData:
			err = l.emitter.Data(*message.Data)
		case planeapi.RelayClose:
			err = l.emitter.Close(*message.Close)
		}
		if err != nil {

			continue
		}
	}
}
