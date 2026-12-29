package subsystem

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/worker/server"
	distributionhandler "github.com/Beam-Network/beam/internal/workload/handlers/distribution"
)

type CircuitTransport struct {
	address string
	token   string

	rules *http.Client

	knownMu sync.Mutex
	known   map[linkRuleKey]knownRule
}

type linkRuleKey struct{ circuit, peer string }

type knownRule struct {
	rule circuit.LinkRule
	at   time.Time
}

func NewCircuitTransport(address, token string) (*CircuitTransport, error) {
	return newCircuitTransport(address, token)
}

const (
	linkRuleTimeout = 5 * time.Second
	linkRuleTTL     = time.Second
	linkRulesKept   = 1024
)

func NewControlCircuitTransport(address, token string) (distributionhandler.Transport, error) {
	return newCircuitTransport(address, token)
}

func newCircuitTransport(address, token string) (*CircuitTransport, error) {
	if strings.TrimSpace(address) == "" {
		return nil, errors.New("isolated distribution subsystem requires the Worker control address")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid Worker control address: %w", err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return &CircuitTransport{address: net.JoinHostPort(host, port), token: token,

		rules: &http.Client{Timeout: linkRuleTimeout, Transport: &http.Transport{
			MaxIdleConns: 64, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute, DisableCompression: true,
			DialContext: shared.TransportDial((&net.Dialer{Timeout: linkRuleTimeout}).DialContext)}},
		known: map[linkRuleKey]knownRule{}}, nil
}

func (t *CircuitTransport) LinkRule(circuitID, peerNodeID string) (circuit.LinkRule, bool) {
	key := linkRuleKey{circuit: circuitID, peer: peerNodeID}
	now := time.Now()
	t.knownMu.Lock()
	if kept, ok := t.known[key]; ok && now.Sub(kept.at) < linkRuleTTL {
		t.knownMu.Unlock()
		return kept.rule, true
	}
	t.knownMu.Unlock()
	rule, known := t.askLinkRule(circuitID, peerNodeID)
	if known {
		t.knownMu.Lock()
		if len(t.known) >= linkRulesKept {
			for old, kept := range t.known {
				if now.Sub(kept.at) >= linkRuleTTL {
					delete(t.known, old)
				}
			}
			if len(t.known) >= linkRulesKept {
				t.known = map[linkRuleKey]knownRule{}
			}
		}
		t.known[key] = knownRule{rule: rule, at: now}
		t.knownMu.Unlock()
	}
	return rule, known
}

func (t *CircuitTransport) askLinkRule(circuitID, peerNodeID string) (circuit.LinkRule, bool) {
	query := url.Values{"circuit_id": []string{circuitID}, "peer_node_id": []string{peerNodeID}}
	request, err := http.NewRequest(http.MethodGet, "http://"+t.address+"/v1/circuits/link-rule?"+query.Encode(), nil)
	if err != nil {
		return circuit.LinkDial, false
	}
	if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
	response, err := t.rules.Do(request)
	if err != nil {
		return circuit.LinkDial, false
	}
	defer response.Body.Close()
	var reply server.LinkRuleReply
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&reply) != nil || !reply.Known {
		return circuit.LinkDial, false
	}
	rule, ok := server.ParseLinkRule(reply.Rule)
	return rule, ok
}

func (t *CircuitTransport) Dial(ctx context.Context, circuitID, peerNodeID string, request circuit.OpenRequest) (*circuit.Conn, error) {
	return t.DialWithFailover(ctx, circuitID, peerNodeID, nil, request)
}

func (t *CircuitTransport) DialWithFailover(ctx context.Context, circuitID, peerNodeID string, standbyNodeIDs []string, request circuit.OpenRequest) (*circuit.Conn, error) {
	metadata, err := json.Marshal(request.Metadata)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"circuit_id":   []string{circuitID},
		"peer_node_id": []string{peerNodeID},
		"channel_id":   []string{request.ChannelID},
		"protocol":     []string{request.Protocol},
		"metadata":     []string{base64.RawURLEncoding.EncodeToString(metadata)},
	}
	query["standby_node_id"] = append([]string(nil), standbyNodeIDs...)
	return t.open(ctx, "/v1/circuits/dial", query)
}

func (t *CircuitTransport) AcceptFor(ctx context.Context, protocol, workloadID string) (*circuit.Conn, error) {
	return t.open(ctx, "/v1/circuits/accept", url.Values{"protocol": []string{protocol}, "workload_id": []string{workloadID}})
}

func (t *CircuitTransport) open(ctx context.Context, path string, query url.Values) (*circuit.Conn, error) {
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", t.address)
	if err != nil {
		return nil, err
	}
	closed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = connection.Close()
		case <-closed:
		}
	}()
	request := &http.Request{
		Method: http.MethodPost, URL: &url.URL{Path: path, RawQuery: query.Encode()},
		Host: t.address, Header: make(http.Header),
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "beam-circuit")
	if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
	if err := request.Write(connection); err != nil {
		close(closed)
		_ = connection.Close()
		return nil, err
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		close(closed)
		_ = connection.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		_ = response.Body.Close()
		close(closed)
		_ = connection.Close()
		return nil, fmt.Errorf("Worker Circuit bridge returned HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	encoded := response.Header.Get("X-Beam-Circuit")
	descriptorBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		close(closed)
		_ = connection.Close()
		return nil, errors.New("Worker Circuit bridge returned invalid metadata")
	}
	var descriptor struct {
		CircuitID  string            `json:"circuit_id"`
		WorkloadID string            `json:"workload_id"`
		Peer       circuit.Peer      `json:"peer"`
		ChannelID  string            `json:"channel_id"`
		Protocol   string            `json:"protocol"`
		Metadata   map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(descriptorBytes, &descriptor); err != nil {
		close(closed)
		_ = connection.Close()
		return nil, errors.New("Worker Circuit bridge returned invalid metadata")
	}
	close(closed)
	return &circuit.Conn{
		Conn:      &bufferedCircuitConnection{Conn: connection, reader: reader},
		CircuitID: descriptor.CircuitID, WorkloadID: descriptor.WorkloadID, Peer: descriptor.Peer,
		ChannelID: descriptor.ChannelID, Protocol: descriptor.Protocol, Metadata: descriptor.Metadata,
	}, nil
}

type bufferedCircuitConnection struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedCircuitConnection) Read(value []byte) (int, error) { return c.reader.Read(value) }
