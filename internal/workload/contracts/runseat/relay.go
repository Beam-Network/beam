package runseat

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	RelayCapability = "run.relay"

	RelayMountPath = "run-relays"

	RelayProgressRuntime = "run_relay_runtime"

	RelayResultBytes = "run_relay_bytes"

	RelayUsage = "run_relay_usage"
)

type RelayAgent struct {
	AgentID      string    `json:"agent_id"`
	TicketSHA256 string    `json:"ticket_sha256"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type Relay struct {
	RunID     string       `json:"run_id"`
	RelayID   string       `json:"relay_id"`
	Agents    []RelayAgent `json:"agents"`
	ExpiresAt time.Time    `json:"expires_at"`

	Workers bool `json:"workers,omitempty"`

	Serve *ServeRelay `json:"serve,omitempty"`
}

type ServeRelay struct {
	TicketSHA256 string `json:"ticket_sha256"`
}

type ServeBack struct {
	RelayID   string    `json:"relay_id"`
	BaseURL   string    `json:"base_url"`
	CertSHA   string    `json:"tls_certificate_sha256"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (b ServeBack) Validate(now time.Time) error {
	switch {
	case !workspaceToken.MatchString(b.RelayID) || !strings.HasPrefix(b.BaseURL, "https://") || !workspaceSHA256.MatchString(b.CertSHA):
		return errors.New("a serve back-link names its relay, its https base URL and its certificate")
	case len(b.Token) != 43:
		return errors.New("a serve back-link carries its relay ticket's token")
	case !now.Before(b.ExpiresAt):
		return errors.New("the serve back-link has expired")
	}
	return nil
}

const (
	ServeRelayMountPath = "serve-relays"

	ServeRelayUpgrade = "serve-relay/v1"

	ServeRelayNamesHeader = "Beam-Serve-Names"

	ServeRelayCapability = "serve.relay"

	ServeRelayedCapability = "serve.relayed"

	ServeBackProgressUp = "run_serve_back_up"

	ServeRelayProof      = "proof"
	ServeRelayProofLabel = "EXPORTER-beam-serve-relay-proof"
)

func ServeRelayProofValue(ticketSHA256 string, exported []byte) string {
	mac := hmac.New(sha256.New, []byte(ticketSHA256))
	mac.Write(exported)
	return hex.EncodeToString(mac.Sum(nil))
}

var relayAgentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,159}$`)

func (r Relay) Validate(now time.Time) error {
	switch {
	case !workspaceToken.MatchString(r.RunID) || !workspaceToken.MatchString(r.RelayID):
		return errors.New("a relay names its run and relay ids")
	case r.Serve != nil:
		if len(r.Agents) != 0 || !workspaceSHA256.MatchString(r.Serve.TicketSHA256) {
			return errors.New("a serve relay carries its ticket's SHA-256 and no agent")
		}
		if !now.Before(r.ExpiresAt) {
			return errors.New("the relay has expired")
		}
		return nil
	case len(r.Agents) != 2:
		return errors.New("a relay joins two agents")
	case !now.Before(r.ExpiresAt):
		return errors.New("the relay has expired")
	}
	for _, agent := range r.Agents {
		if !relayAgentID.MatchString(agent.AgentID) || !workspaceSHA256.MatchString(agent.TicketSHA256) {
			return errors.New("a relay's agent names its agent id and its ticket's SHA-256")
		}
	}
	if !(r.Agents[0].AgentID < r.Agents[1].AgentID) || r.Agents[0].TicketSHA256 == r.Agents[1].TicketSHA256 {
		return errors.New("a relay's two agents are distinct, in code-point order, each with its own ticket")
	}
	return nil
}

func RelayReference(runID, relayID string) string { return runID + "/" + relayID }

type RelayUsageReport struct {
	StartedAt time.Time `json:"started_at"`
	Bytes     [2]int64  `json:"bytes"`
}
