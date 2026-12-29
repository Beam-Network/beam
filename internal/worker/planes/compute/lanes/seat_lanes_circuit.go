package lanes

import (
	"context"
	"errors"
	"io"
	"log"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	circuitLinkRetryMin = time.Second
	circuitLinkRetryMax = 10 * time.Second

	circuitHelloTimeout = 15 * time.Second

	laneSettleTimeout = 3 * time.Second

	circuitRun = "run_id"
)

type LaneCircuits interface {
	Dial(ctx context.Context, circuitID, peerNodeID string, request circuit.OpenRequest) (*circuit.Conn, error)
	AcceptFor(ctx context.Context, protocol, workloadID string) (*circuit.Conn, error)

	LinkRule(circuitID, peerNodeID string) (circuit.LinkRule, bool)
}

func (r *workerRun) hostOf(seat string) (string, bool) {
	r.keysMu.RLock()
	defer r.keysMu.RUnlock()
	if host, found := r.hosts[seat]; found {
		return host, true
	}
	host, found := r.agents[seat]
	return host, found
}

func (r *workerRun) isLocal(seat string) bool {
	r.keysMu.RLock()
	defer r.keysMu.RUnlock()
	return r.local[seat]
}

func (r *workerRun) holdsSeat(node string) bool {
	r.keysMu.RLock()
	defer r.keysMu.RUnlock()
	for _, host := range r.hosts {
		if host == node {
			return true
		}
	}
	return false
}

func (r *workerRun) circuits() LaneCircuits {
	if r.owner.circuits == nil {
		return nil
	}
	return r.owner.circuits()
}

func (r *workerRun) linkPeers(circuitID string, grants []runcontrol.PairGrant) {
	service := r.circuits()
	if service == nil {
		log.Printf("run %s lanes: this Worker has no circuit service: its pairs with other Workers wait", r.run)
		return
	}
	r.mu.Lock()
	r.circuit = circuitID
	accept := !r.accepting
	r.accepting = true
	r.mu.Unlock()
	if accept {

		shared.Go(func() { r.acceptLinks(service, circuitID) })
	}
	for _, grant := range grants {
		if grant.Carrier != runstream.CarrierCircuit {
			continue
		}
		for _, seat := range []string{grant.FromSeat, grant.ToSeat} {
			if r.isLocal(seat) {
				continue
			}
			node, found := r.hostOf(seat)
			if !found {
				r.note("host "+seat, "%s %s→%s waits: no Worker is named for seat %s yet", grant.Lane, grant.FromSeat, grant.ToSeat, seat)
				continue
			}

			r.watchLink(service, circuitID, node)
		}
	}
}

func (r *workerRun) applyLinkRule(service LaneCircuits, circuitID, node string, rule circuit.LinkRule) {
	self := r.owner.nodeID
	switch rule {
	case circuit.LinkDial:
		r.keepLink(service, circuitID, node)
	case circuit.LinkNeedsRelay:
		r.note("relay "+node, "the link with node %s needs a relay: neither this Worker (%s) nor it has a circuit endpoint", node, self)
	case circuit.LinkWait:
		r.note("wait "+node, "waits for node %s to dial the circuit link (a Worker without an endpoint dials, else the lower node id; this Worker is %s)", node, self)
	}
}

const linkWatchPoll = 500 * time.Millisecond

func (r *workerRun) watchLink(service LaneCircuits, circuitID, node string) {
	r.mu.Lock()
	if r.planning[node] || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	r.planning[node] = true
	r.mu.Unlock()
	shared.Go(func() {
		defer func() {
			r.mu.Lock()
			delete(r.planning, node)
			r.mu.Unlock()
		}()
		last, applied := circuit.LinkRule(-1), false
		for r.ctx.Err() == nil {
			rule, known := service.LinkRule(circuitID, node)
			switch {
			case !known && !applied:
				r.note("plan "+node, "waits for the circuit plan naming node %s (circuit %s) to know which Worker dials", node, circuitID)
			case known && (rule != last || rule == circuit.LinkDial):

				r.applyLinkRule(service, circuitID, node, rule)
				last, applied = rule, true
			}
			if !SleepContext(r.ctx, linkWatchPoll) {
				return
			}
		}
	})
}

func (r *workerRun) acceptLinks(service LaneCircuits, circuitID string) {
	for r.ctx.Err() == nil {
		conn, err := service.AcceptFor(r.ctx, runseat.StreamProtocol, circuitID)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			log.Printf("run %s lanes: accept a circuit link: %v", r.run, err)
			if !SleepContext(r.ctx, circuitLinkRetryMin) {
				return
			}
			continue
		}
		node := conn.Peer.NodeID
		if conn.Metadata[circuitRun] != r.run || node == r.owner.nodeID || !r.holdsSeat(node) {
			log.Printf("run %s lanes: refuse a circuit link from node %s: it holds no seat of the run here (run %q)", r.run, node, conn.Metadata[circuitRun])
			_ = conn.Close()
			continue
		}
		go func() {
			if err := r.attachLink(node, newLinkConn(conn)); err != nil {
				log.Printf("run %s lanes: the circuit link of node %s: %v", r.run, node, err)
				return
			}
			log.Printf("run %s lanes: circuit link with node %s up (accepted)", r.run, node)
		}()
	}
}

func (r *workerRun) attachLink(node string, conn *linkConn) error {
	timer := time.AfterFunc(circuitHelloTimeout, func() { _ = conn.Close() })
	err := r.lanes.Attach(node, runstream.CarrierCircuit, conn)
	if !timer.Stop() && err == nil {
		err = errors.New("the peer's hello came too late")
	}
	return err
}

func (r *workerRun) keepLink(service LaneCircuits, circuitID, node string) {
	r.mu.Lock()
	if r.links[node] || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	r.links[node] = true
	r.mu.Unlock()
	log.Printf("run %s lanes: dials node %s for the circuit link (circuit %s)", r.run, node, circuitID)
	go func() {
		wait := time.Duration(0)
		for r.ctx.Err() == nil {

			if rule, known := service.LinkRule(circuitID, node); known && rule != circuit.LinkDial {

				r.mu.Lock()
				delete(r.links, node)
				r.mu.Unlock()
				return
			}
			opened := time.Now()
			conn, err := r.openLink(service, circuitID, node)
			if err == nil {
				log.Printf("run %s lanes: circuit link with node %s up (dialed)", r.run, node)
				select {
				case <-conn.done:
				case <-r.ctx.Done():
					_ = conn.Close()
					return
				}
				if time.Since(opened) >= circuitLinkRetryMax {

					wait = 0
					continue
				}
				err = errors.New("the link ended")
			}
			wait = min(max(2*wait, circuitLinkRetryMin), circuitLinkRetryMax)
			log.Printf("run %s lanes: the circuit link to node %s: %v (again in %s)", r.run, node, err, wait)
			if !SleepContext(r.ctx, wait) {
				return
			}
		}
	}()
}

func (r *workerRun) openLink(service LaneCircuits, circuitID, node string) (*linkConn, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	stream, err := service.Dial(ctx, circuitID, node, circuit.OpenRequest{Protocol: runseat.StreamProtocol,
		Metadata: map[string]string{circuitRun: r.run}})
	if err != nil {
		return nil, err
	}
	conn := newLinkConn(stream)
	if err := r.attachLink(node, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

type linkConn struct {
	io.ReadWriteCloser
	once sync.Once
	done chan struct{}
}

func newLinkConn(stream io.ReadWriteCloser) *linkConn {
	return &linkConn{ReadWriteCloser: stream, done: make(chan struct{})}
}

func (c *linkConn) Close() error {
	err := c.ReadWriteCloser.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

func SleepContext(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
