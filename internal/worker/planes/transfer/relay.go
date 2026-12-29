package transfer

import (
	"log"
	"sync"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
)

type relayServer struct {
	service *storageprobe.Service

	mu    sync.Mutex
	links map[string]*storageprobe.Link
}

func newRelayServer(service *storageprobe.Service) *relayServer {
	return &relayServer{service: service, links: map[string]*storageprobe.Link{}}
}

func (r *relayServer) handle(message planeapi.RelayMessage, send func(planeapi.RelayMessage) error) {
	switch message.Op {
	case planeapi.RelayBind:
		link := r.service.Bind(message.Hotkey, relayEmitter{link: message.Link, send: send})
		r.mu.Lock()
		previous := r.links[message.Link]
		r.links[message.Link] = link
		r.mu.Unlock()
		if previous != nil {
			previous.CloseAll()
		}
		return
	case planeapi.RelayUnbind:
		r.mu.Lock()
		link := r.links[message.Link]
		delete(r.links, message.Link)
		r.mu.Unlock()
		if link != nil {
			link.CloseAll()
		}
		return
	}
	r.mu.Lock()
	link := r.links[message.Link]
	r.mu.Unlock()
	if link == nil {
		log.Printf("transfer plane: relay message %q of an unbound link", message.Op)
		return
	}
	switch {
	case message.Op == planeapi.RelayOpen && message.Open != nil:
		link.Open(*message.Open)
	case message.Op == planeapi.RelayData && message.Data != nil:
		link.Data(*message.Data)
	case message.Op == planeapi.RelayClose && message.Close != nil:
		link.Close(*message.Close)
	default:
		log.Printf("transfer plane: unexpected relay message %q", message.Op)
	}
}

func (r *relayServer) closeAll() {
	r.mu.Lock()
	links := r.links
	r.links = map[string]*storageprobe.Link{}
	r.mu.Unlock()
	for _, link := range links {
		link.CloseAll()
	}
}

type relayEmitter struct {
	link string
	send func(planeapi.RelayMessage) error
}

func (e relayEmitter) Opened(value contracts.StorageProbeRelayOpened) error {
	return e.send(planeapi.RelayMessage{Link: e.link, Op: planeapi.RelayOpened, Opened: &value})
}

func (e relayEmitter) Data(value contracts.StorageProbeRelayData) error {
	return e.send(planeapi.RelayMessage{Link: e.link, Op: planeapi.RelayData, Data: &value})
}

func (e relayEmitter) Close(value contracts.StorageProbeRelayClose) error {
	return e.send(planeapi.RelayMessage{Link: e.link, Op: planeapi.RelayClose, Close: &value})
}
