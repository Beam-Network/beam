package circuit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
)

const muxProtocol = "beam-mux/1"

type streamAck struct {
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

type muxSession struct {
	key       string
	circuitID string
	peerNode  string
	initiator string
	plan      Plan
	peer      Peer
	session   *yamux.Session
}

func (s *Service) dialMux(ctx context.Context, circuitID, peerNodeID string, request OpenRequest) (*Conn, error) {
	plan, peer, err := s.table.Authorize(circuitID, s.identity.NodeID, peerNodeID, time.Now())
	if err != nil {
		return nil, err
	}
	if request.ChannelID == "" {
		request.ChannelID, err = randomToken(16)
		if err != nil {
			return nil, err
		}
	}
	if err := validateOpenRequest(request); err != nil {
		return nil, err
	}
	physical, err := s.sessionFor(ctx, plan, peer)
	if err != nil {
		return nil, err
	}
	stream, err := physical.session.OpenStream()
	if err != nil {
		s.dropMuxSession(physical)
		physical, err = s.sessionFor(ctx, plan, peer)
		if err != nil {
			return nil, err
		}
		stream, err = physical.session.OpenStream()
		if err != nil {
			return nil, fmt.Errorf("open multiplexed circuit stream: %w", err)
		}
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline || time.Until(deadline) > 10*time.Second {
		deadline = time.Now().Add(10 * time.Second)
	}
	_ = stream.SetDeadline(deadline)
	if err := writeHandshake(stream, request); err != nil {
		stream.Close()
		return nil, err
	}
	var acknowledgement streamAck
	if err := readHandshake(stream, &acknowledgement); err != nil {
		stream.Close()
		return nil, err
	}
	if !acknowledgement.Accepted {
		stream.Close()
		return nil, fmt.Errorf("multiplexed circuit stream rejected: %s", acknowledgement.Error)
	}
	_ = stream.SetDeadline(time.Time{})
	tracked, err := s.track(stream, plan, peer, request)
	if err != nil {
		stream.Close()
		return nil, err
	}
	return tracked, nil
}

func (s *Service) sessionFor(ctx context.Context, plan Plan, peer Peer) (*muxSession, error) {
	key := muxSessionKey(plan.CircuitID, peer.NodeID)
	s.sessionMu.Lock()
	for {
		if current := s.sessions[key]; current != nil && !current.session.IsClosed() && current.plan.PlanVersion == plan.PlanVersion {
			s.sessionMu.Unlock()
			return current, nil
		}
		_, relayed := plan.Relay(s.identity.NodeID, peer.NodeID)
		if relayed && peer.NodeID < s.identity.NodeID {

			s.sessionMu.Unlock()
			return s.awaitSession(ctx, plan, peer, relayHandshakeWait)
		}
		if !relayed && peer.DialOnly() {

			s.sessionMu.Unlock()
			if self, ok := plan.Peer(s.identity.NodeID); ok && self.DialOnly() {
				return nil, fmt.Errorf("node %s and this Worker are both dial_only: no direct circuit link joins them", peer.NodeID)
			}
			return s.awaitInboundSession(ctx, plan, peer)
		}

		inflight := s.dialing[key]
		if inflight == nil {
			break
		}
		s.sessionMu.Unlock()
		select {
		case <-inflight:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.sessionMu.Lock()
	}
	done := make(chan struct{})
	s.dialing[key] = done
	s.sessionMu.Unlock()
	finish := func() {
		delete(s.dialing, key)
		close(done)
	}
	var connection *tls.Conn
	var err error
	if relay, relayed := plan.Relay(s.identity.NodeID, peer.NodeID); relayed {
		connection, err = s.dialRelayClient(ctx, plan, peer, relay)
	} else {
		connection, err = s.dialMuxConnection(ctx, plan, peer)
	}
	if err != nil {
		s.sessionMu.Lock()
		finish()
		s.sessionMu.Unlock()
		return nil, err
	}
	configuration := yamux.DefaultConfig()
	configuration.LogOutput = io.Discard
	configuration.AcceptBacklog = 256
	configuration.StreamOpenTimeout = 10 * time.Second
	multiplexer, err := yamux.Client(connection, configuration)
	if err != nil {
		connection.Close()
		s.sessionMu.Lock()
		finish()
		s.sessionMu.Unlock()
		return nil, err
	}
	candidate := &muxSession{key: key, circuitID: plan.CircuitID, peerNode: peer.NodeID,
		initiator: s.identity.NodeID, plan: plan, peer: peer, session: multiplexer}
	s.sessionMu.Lock()

	if current, ok := s.table.Plan(plan.CircuitID); !ok || current.PlanVersion != plan.PlanVersion || !time.Now().Before(current.ExpiresAt) || s.isClosed() {
		finish()
		s.sessionMu.Unlock()
		_ = candidate.session.Close()
		return nil, fmt.Errorf("circuit %s moved on while dialling node %s", plan.CircuitID, peer.NodeID)
	}
	selected, installed := s.installMuxSessionLocked(candidate)
	finish()
	s.sessionMu.Unlock()
	if installed {
		go s.acceptMuxStreams(selected)
	} else {
		_ = candidate.session.Close()
	}
	return selected, nil
}

const inboundSessionWait = 10 * time.Second

func (s *Service) awaitInboundSession(ctx context.Context, plan Plan, peer Peer) (*muxSession, error) {
	return s.awaitSession(ctx, plan, peer, inboundSessionWait)
}

func (s *Service) awaitSession(ctx context.Context, plan Plan, peer Peer, wait time.Duration) (*muxSession, error) {
	key := muxSessionKey(plan.CircuitID, peer.NodeID)
	deadline := time.Now().Add(wait)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	for {
		s.sessionMu.Lock()
		current := s.sessions[key]
		s.sessionMu.Unlock()
		if current != nil && !current.session.IsClosed() && current.plan.PlanVersion == plan.PlanVersion {
			return current, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: node %s has not dialled this Worker", ErrPeerDialsIn, peer.NodeID)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.closed:
			return nil, errors.New("circuit service closed")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

var ErrPeerDialsIn = errors.New("dial_only circuit peer dials in")

const (
	dialOutRetry    = 2 * time.Second
	dialOutRetryMax = 5 * time.Minute

	relayRetryMax = 20 * time.Second
)

type dialOutState struct {
	next    time.Time
	wait    time.Duration
	version uint64
}

func (s *Service) dialOut(ctx context.Context, now time.Time) {
	for _, plan := range s.table.Plans() {
		self, ok := plan.Peer(s.identity.NodeID)
		if !ok || !now.Before(plan.ExpiresAt) {
			continue
		}
		s.relayOut(ctx, plan, now)
		if !self.DialOnly() {
			continue
		}
		for _, peer := range plan.Peers {
			if _, relayed := plan.Relay(self.NodeID, peer.NodeID); peer.NodeID == s.identity.NodeID || peer.DialOnly() || relayed {
				continue
			}
			key := muxSessionKey(plan.CircuitID, peer.NodeID)
			s.sessionMu.Lock()
			current := s.sessions[key]
			live := current != nil && !current.session.IsClosed() && current.plan.PlanVersion == plan.PlanVersion
			state := s.dialedOut[key]
			if state.version != plan.PlanVersion {
				state = dialOutState{version: plan.PlanVersion}
			}
			due := !live && s.dialing[key] == nil && !now.Before(state.next)
			if due {

				s.dialedOut[key] = dialOutState{next: now.Add(dialOutRetryMax), wait: state.wait, version: plan.PlanVersion}
			}
			s.sessionMu.Unlock()
			if !due {
				continue
			}
			go func() {
				dialContext, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				_, err := s.sessionFor(dialContext, plan, peer)
				s.sessionMu.Lock()
				defer s.sessionMu.Unlock()
				if current, ok := s.dialedOut[key]; !ok || current.version != plan.PlanVersion {
					return
				}
				if err == nil {
					delete(s.dialedOut, key)
					return
				}
				wait := min(max(2*state.wait, dialOutRetry), dialOutRetryMax)
				s.dialedOut[key] = dialOutState{next: time.Now().Add(wait), wait: wait, version: plan.PlanVersion}
				if ctx.Err() == nil {
					log.Printf("circuit %s: this dial_only Worker could not reach node %s: %v (again in %s)", plan.CircuitID, peer.NodeID, err, wait)
				}
			}()
		}
	}
}

func (s *Service) relayOut(ctx context.Context, plan Plan, now time.Time) {
	for _, relay := range plan.Relays {
		var peerNode string
		switch s.identity.NodeID {
		case relay.Nodes[0]:
			peerNode = relay.Nodes[1]
		case relay.Nodes[1]:
			peerNode = relay.Nodes[0]
		default:
			continue
		}
		if relay.Tokens[s.identity.NodeID] == "" {
			continue
		}
		peer, ok := plan.Peer(peerNode)
		if !ok {
			continue
		}
		key := muxSessionKey(plan.CircuitID, peer.NodeID)
		s.sessionMu.Lock()
		current := s.sessions[key]
		live := current != nil && !current.session.IsClosed() && current.plan.PlanVersion == plan.PlanVersion
		state := s.dialedOut[key]
		if state.version != plan.PlanVersion {
			state = dialOutState{version: plan.PlanVersion}
		}
		due := !live && s.dialing[key] == nil && !now.Before(state.next)
		if due {
			s.dialedOut[key] = dialOutState{next: now.Add(relayHandshakeWait + dialOutRetry), wait: state.wait, version: plan.PlanVersion}
		}
		s.sessionMu.Unlock()
		if !due {
			continue
		}
		go func() {
			dialContext, cancel := context.WithTimeout(ctx, relayHandshakeWait+5*time.Second)
			defer cancel()
			var err error
			if s.identity.NodeID < peer.NodeID {
				_, err = s.sessionFor(dialContext, plan, peer)
			} else {
				err = s.serveRelay(dialContext, plan, key, relay, peer.NodeID)
			}
			s.sessionMu.Lock()
			defer s.sessionMu.Unlock()
			if current, ok := s.dialedOut[key]; !ok || current.version != plan.PlanVersion {
				return
			}
			if err == nil {

				s.dialedOut[key] = dialOutState{version: plan.PlanVersion}
				return
			}

			wait := min(max(2*state.wait, dialOutRetry), relayRetryMax)
			s.dialedOut[key] = dialOutState{next: time.Now().Add(wait), wait: wait, version: plan.PlanVersion}
			if ctx.Err() == nil {
				log.Printf("circuit %s: relay %s to node %s: %v (again in %s)", plan.CircuitID, relay.RelayID, peer.NodeID, err, wait)
			}
		}()
	}
}

func (s *Service) dialMuxConnection(ctx context.Context, plan Plan, peer Peer) (*tls.Conn, error) {
	clientConfig := s.config.Clone()
	clientConfig.ClientAuth = tls.NoClientCert
	clientConfig.NextProtos = []string{MuxALPN}
	clientConfig.InsecureSkipVerify = true
	clientConfig.VerifyConnection = func(state tls.ConnectionState) error {
		return verifyPeerState(state, peer.NodeID, MuxALPN)
	}
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: clientConfig}
	endpoints := append([]string{peer.Endpoint}, peer.StandbyEndpoints...)
	var failures []error
	for _, endpoint := range endpoints {
		raw, err := dialer.DialContext(ctx, "tcp", endpoint)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", endpoint, err))
			continue
		}
		connection := raw.(*tls.Conn)
		if err := s.authenticateMuxClient(connection, plan, peer); err != nil {
			connection.Close()
			failures = append(failures, fmt.Errorf("%s: %w", endpoint, err))
			continue
		}
		return connection, nil
	}
	return nil, fmt.Errorf("all endpoints for %s failed: %w", peer.NodeID, errors.Join(failures...))
}

func (s *Service) authenticateMuxClient(connection *tls.Conn, plan Plan, peer Peer) error {
	nonce, err := randomToken(24)
	if err != nil {
		return err
	}
	channelID, err := randomToken(16)
	if err != nil {
		return err
	}
	message := hello{CircuitID: plan.CircuitID, PlanVersion: plan.PlanVersion,
		FromNodeID: s.identity.NodeID, ToNodeID: peer.NodeID, ChannelID: channelID,
		Protocol: muxProtocol, Nonce: nonce}
	message.Proof = helloProof(plan.Token, message)
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
	if err := writeHandshake(connection, message); err != nil {
		return err
	}
	var acknowledgement helloAck
	if err := readHandshake(connection, &acknowledgement); err != nil {
		return err
	}
	if acknowledgement.CircuitID != plan.CircuitID || acknowledgement.PlanVersion != plan.PlanVersion ||
		acknowledgement.FromNodeID != peer.NodeID || acknowledgement.ToNodeID != s.identity.NodeID ||
		acknowledgement.ChannelID != channelID || acknowledgement.ClientNonce != nonce ||
		!verifyAckProof(plan.Token, acknowledgement) {
		return errors.New("invalid multiplexed circuit acknowledgement")
	}
	return connection.SetDeadline(time.Time{})
}

func (s *Service) acceptMuxConnection(ctx context.Context, connection *tls.Conn) {
	selected, err := s.acceptMuxHello(connection, "")
	if err != nil {
		return
	}
	select {
	case <-selected.session.CloseChan():
	case <-ctx.Done():
		_ = selected.session.Close()
	}
}

func (s *Service) acceptMuxHello(connection *tls.Conn, expected string) (*muxSession, error) {
	_ = connection.SetReadDeadline(time.Now().Add(10 * time.Second))
	var message hello
	if err := readHandshake(connection, &message); err != nil || message.ToNodeID != s.identity.NodeID || message.Protocol != muxProtocol ||
		(expected != "" && message.FromNodeID != expected) {
		connection.Close()
		return nil, errors.New("invalid multiplexed circuit hello")
	}
	if err := verifyPeerState(connection.ConnectionState(), message.FromNodeID, MuxALPN); err != nil {
		connection.Close()
		return nil, err
	}
	plan, peer, err := s.table.Authorize(message.CircuitID, s.identity.NodeID, message.FromNodeID, time.Now())
	if err != nil || plan.PlanVersion != message.PlanVersion || !verifyHelloProof(plan.Token, message) {
		connection.Close()
		return nil, errors.New("the circuit hello is not authorized")
	}
	serverNonce, err := randomToken(24)
	if err != nil {
		connection.Close()
		return nil, err
	}
	acknowledgement := helloAck{CircuitID: plan.CircuitID, PlanVersion: plan.PlanVersion,
		FromNodeID: s.identity.NodeID, ToNodeID: peer.NodeID, ChannelID: message.ChannelID,
		ClientNonce: message.Nonce, ServerNonce: serverNonce}
	acknowledgement.Proof = ackProof(plan.Token, acknowledgement)
	if err := writeHandshake(connection, acknowledgement); err != nil {
		connection.Close()
		return nil, err
	}
	_ = connection.SetDeadline(time.Time{})
	configuration := yamux.DefaultConfig()
	configuration.LogOutput = io.Discard
	configuration.AcceptBacklog = 256
	configuration.StreamOpenTimeout = 10 * time.Second
	multiplexer, err := yamux.Server(connection, configuration)
	if err != nil {
		connection.Close()
		return nil, err
	}
	candidate := &muxSession{key: muxSessionKey(plan.CircuitID, peer.NodeID), circuitID: plan.CircuitID,
		peerNode: peer.NodeID, initiator: peer.NodeID, plan: plan, peer: peer, session: multiplexer}
	s.sessionMu.Lock()
	selected, installed := s.installMuxSessionLocked(candidate)
	s.sessionMu.Unlock()
	if !installed {
		_ = candidate.session.Close()
		return nil, errors.New("a session with the peer is already installed")
	}
	go s.acceptMuxStreams(selected)
	return selected, nil
}

func (s *Service) installMuxSessionLocked(candidate *muxSession) (*muxSession, bool) {
	current := s.sessions[candidate.key]
	if current != nil && !current.session.IsClosed() && current.plan.PlanVersion == candidate.plan.PlanVersion {
		if current.initiator < candidate.initiator || current.initiator == candidate.initiator {
			return current, false
		}
		_ = current.session.Close()
	} else if current != nil {
		_ = current.session.Close()
	}
	s.sessions[candidate.key] = candidate
	return candidate, true
}

func (s *Service) acceptMuxStreams(physical *muxSession) {
	defer s.dropMuxSession(physical)
	for {
		stream, err := physical.session.AcceptStream()
		if err != nil {
			return
		}
		go s.acceptMuxStream(physical, stream)
	}
}

func (s *Service) acceptMuxStream(physical *muxSession, stream net.Conn) {
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	var request OpenRequest
	if err := readHandshake(stream, &request); err != nil || validateOpenRequest(request) != nil {
		_ = writeHandshake(stream, streamAck{Error: "invalid open request"})
		stream.Close()
		return
	}
	plan, peer, err := s.table.Authorize(physical.circuitID, s.identity.NodeID, physical.peerNode, time.Now())
	if err != nil || plan.PlanVersion != physical.plan.PlanVersion {
		_ = writeHandshake(stream, streamAck{Error: "circuit authorization expired"})
		stream.Close()
		return
	}
	accepted, err := s.track(stream, plan, peer, request)
	if err != nil {
		_ = writeHandshake(stream, streamAck{Error: err.Error()})
		stream.Close()
		return
	}
	if err := writeHandshake(stream, streamAck{Accepted: true}); err != nil {
		accepted.Close()
		return
	}
	_ = stream.SetDeadline(time.Time{})
	if !s.deliverAccepted(accepted) {
		accepted.Close()
	}
}

func muxSessionKey(circuitID, peerNodeID string) string { return circuitID + "\x00" + peerNodeID }

func (s *Service) dropMuxSession(session *muxSession) {
	s.sessionMu.Lock()
	if s.sessions[session.key] == session {
		delete(s.sessions, session.key)
	}
	s.sessionMu.Unlock()
	_ = session.session.Close()
}

func (s *Service) closeMuxCircuit(circuitID string) {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	prefix := circuitID + "\x00"
	for key, session := range s.sessions {
		if strings.HasPrefix(key, prefix) {
			delete(s.sessions, key)
			_ = session.session.Close()
		}
	}

	for key := range s.dialedOut {
		if strings.HasPrefix(key, prefix) {
			delete(s.dialedOut, key)
		}
	}
}

func (s *Service) closeAllMuxSessions() {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	for key, session := range s.sessions {
		delete(s.sessions, key)
		_ = session.session.Close()
	}
}
