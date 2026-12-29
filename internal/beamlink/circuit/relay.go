package circuit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

const RelayUpgrade = "run-relay/v1"

const relayHandshakeWait = 70 * time.Second

type PlanRelay struct {
	RelayID    string            `json:"relay_id"`
	Nodes      [2]string         `json:"nodes"`
	URL        string            `json:"url"`
	CertSHA256 string            `json:"tls_certificate_sha256"`
	Tokens     map[string]string `json:"tokens"`
}

var (
	relayToken  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	relayDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func (p Plan) validateRelays() error {
	pairs := map[[2]string]bool{}
	for _, relay := range p.Relays {
		a, b := relay.Nodes[0], relay.Nodes[1]
		_, aOK := p.Peer(a)
		_, bOK := p.Peer(b)
		switch {
		case !aOK || !bOK || !(a < b):
			return fmt.Errorf("relay %s joins two different peers of the plan, in code-point order", relay.RelayID)
		case pairs[relay.Nodes]:
			return fmt.Errorf("two relays join %s and %s", a, b)
		case !relayDigest.MatchString(relay.CertSHA256):
			return fmt.Errorf("relay %s names no certificate digest", relay.RelayID)
		case len(relay.Tokens) == 0 || !relayTokensOf(relay, a, b):
			return fmt.Errorf("relay %s carries a ticket for one or both of its nodes only", relay.RelayID)
		}
		parsed, err := url.Parse(relay.URL)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return fmt.Errorf("relay %s has no https endpoint", relay.RelayID)
		}
		pairs[relay.Nodes] = true
	}
	return nil
}

func RelaysRefresh(current, next Plan) bool {
	if current.CircuitID != next.CircuitID || current.PlanVersion != next.PlanVersion {
		return false
	}
	current.Relays, next.Relays = nil, nil
	left, leftErr := json.Marshal(current)
	right, rightErr := json.Marshal(next)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func relayTokensOf(relay PlanRelay, a, b string) bool {
	for node, token := range relay.Tokens {
		if (node != a && node != b) || !relayToken.MatchString(token) {
			return false
		}
	}
	return true
}

func (p Plan) Relay(self, peer string) (PlanRelay, bool) {
	a, b := self, peer
	if b < a {
		a, b = b, a
	}
	for _, relay := range p.Relays {
		if relay.Nodes == [2]string{a, b} && relay.Tokens[self] != "" {
			return relay, true
		}
	}
	return PlanRelay{}, false
}

func dialRelay(ctx context.Context, relay PlanRelay, token string) (net.Conn, error) {
	endpoint, err := url.Parse(relay.URL)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{

		ServerName: relay.CertSHA256[:32] + "." + relay.CertSHA256[32:] + ".room-worker.invalid",
		MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("the relay presented no certificate")
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != relay.CertSHA256 {
				return errors.New("the relay's certificate is not the pinned one")
			}
			return nil
		},
	}
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: config}
	raw, err := dialer.DialContext(ctx, "tcp", endpoint.Host)
	if err != nil {
		return nil, err
	}
	_ = raw.SetDeadline(time.Now().Add(relayHandshakeWait))
	request := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\nAuthorization: Bearer %s\r\n\r\n",
		endpoint.RequestURI(), endpoint.Host, RelayUpgrade, token)
	if _, err := raw.Write([]byte(request)); err != nil {
		raw.Close()
		return nil, err
	}
	reader := bufio.NewReader(raw)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("relay upgrade: %w", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		raw.Close()
		return nil, fmt.Errorf("relay upgrade refused: %s", response.Status)
	}
	return &bufferedConn{Conn: raw, reader: reader}, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (s *Service) dialRelayClient(ctx context.Context, plan Plan, peer Peer, relay PlanRelay) (*tls.Conn, error) {
	raw, err := dialRelay(ctx, relay, relay.Tokens[s.identity.NodeID])
	if err != nil {
		return nil, err
	}
	clientConfig := s.config.Clone()
	clientConfig.ClientAuth = tls.NoClientCert
	clientConfig.NextProtos = []string{MuxALPN}
	clientConfig.InsecureSkipVerify = true
	clientConfig.VerifyConnection = func(state tls.ConnectionState) error {
		return verifyPeerState(state, peer.NodeID, MuxALPN)
	}
	connection := tls.Client(raw, clientConfig)
	_ = connection.SetDeadline(time.Now().Add(relayHandshakeWait))
	if err := connection.HandshakeContext(ctx); err != nil {
		connection.Close()
		return nil, fmt.Errorf("circuit TLS through relay %s: %w", relay.RelayID, err)
	}
	if err := s.authenticateMuxClient(connection, plan, peer); err != nil {
		connection.Close()
		return nil, err
	}
	return connection, nil
}

func (s *Service) serveRelay(ctx context.Context, plan Plan, key string, relay PlanRelay, peerNode string) error {
	s.sessionMu.Lock()
	if s.dialing[key] != nil {
		s.sessionMu.Unlock()
		return errors.New("this side of the relay is being opened")
	}
	done := make(chan struct{})
	s.dialing[key] = done
	s.sessionMu.Unlock()
	defer func() {
		s.sessionMu.Lock()
		delete(s.dialing, key)
		close(done)
		s.sessionMu.Unlock()
	}()
	raw, err := dialRelay(ctx, relay, relay.Tokens[s.identity.NodeID])
	if err != nil {
		return err
	}
	connection := tls.Server(raw, s.config.Clone())
	_ = connection.SetDeadline(time.Now().Add(relayHandshakeWait))
	if err := connection.HandshakeContext(ctx); err != nil {
		connection.Close()
		return fmt.Errorf("circuit TLS through relay %s: %w", relay.RelayID, err)
	}
	selected, err := s.acceptMuxHello(connection, peerNode)
	if err != nil {
		return fmt.Errorf("circuit hello through relay %s: %w", relay.RelayID, err)
	}

	current, ok := s.table.Plan(plan.CircuitID)
	if selected.circuitID != plan.CircuitID || !ok || current.PlanVersion != selected.plan.PlanVersion || s.isClosed() {
		_ = selected.session.Close()
		return fmt.Errorf("circuit %s moved on while relay %s was opened", plan.CircuitID, relay.RelayID)
	}
	return nil
}
