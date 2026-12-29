package runcontrol

const (
	RunRelaysProtocol = "run-relays/v1"

	RunRelayUpgrade = "run-relay/v1"

	RelayOfferSeconds = 30

	RelayPairWaitSeconds = 60
)

var relayOfferRejectionReasons = []string{"no_capacity", "policy_refused"}

type RelayAgent struct {
	AgentID string      `json:"agent_id"`
	Ticket  ServeTicket `json:"ticket"`
}

type RelayWorkerEnd struct {
	SeatID    string      `json:"seat_id"`
	AttemptID string      `json:"attempt_id"`
	Hotkey    string      `json:"hotkey"`
	Ticket    ServeTicket `json:"ticket"`
}

type RelayOffer struct {
	Header
	RunID          string           `json:"run_id"`
	RelayID        string           `json:"relay_id"`
	OfferExpiresAt string           `json:"offer_expires_at"`
	ExpiresAt      string           `json:"expires_at"`
	Agents         []RelayAgent     `json:"agents,omitempty"`
	Workers        []RelayWorkerEnd `json:"workers,omitempty"`
}

type RelayPeer struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	Hotkey    string `json:"hotkey"`
}

type RelayRoute struct {
	Header
	RunID     string          `json:"run_id"`
	RelayID   string          `json:"relay_id"`
	SeatID    string          `json:"seat_id"`
	AttemptID string          `json:"attempt_id"`
	Peer      RelayPeer       `json:"peer"`
	Runtime   SeatEndpoint    `json:"runtime"`
	Ticket    LaneTicketGrant `json:"ticket"`
}

type RelayRouteAck struct {
	AckHeader
	RelayID *string `json:"relay_id"`
}

type RelayUsage struct {
	Header
	RunID     string    `json:"run_id"`
	RelayID   string    `json:"relay_id"`
	StartedAt string    `json:"started_at"`
	EndedAt   *string   `json:"ended_at"`
	Bytes     [2]uint64 `json:"bytes"`
}

type RelayUsageAck struct {
	AckHeader
	RelayID *string `json:"relay_id"`
}

type RelayRelease struct {
	Header
	RunID   string `json:"run_id"`
	RelayID string `json:"relay_id"`
}

type RelayProvisioned struct {
	Header
	RunID         string       `json:"run_id"`
	RelayID       string       `json:"relay_id"`
	ProvisionedAt string       `json:"provisioned_at"`
	Runtime       SeatEndpoint `json:"runtime"`
}

type RelayProvisionedAck struct {
	AckHeader
	RelayID *string `json:"relay_id"`
}

type RelayOfferRejected struct {
	Header
	RunID   string  `json:"run_id"`
	RelayID string  `json:"relay_id"`
	Reason  string  `json:"reason"`
	Detail  *string `json:"detail"`
}

type RelayOfferRejectedAck struct {
	AckHeader
	RelayID *string `json:"relay_id"`
}

type SeatRelay struct {
	RelayID string          `json:"relay_id"`
	AgentID string          `json:"agent_id"`
	Runtime SeatEndpoint    `json:"runtime"`
	Ticket  LaneTicketGrant `json:"ticket"`
}

var (
	runRelaysRuntime = object(
		req("protocol", literal(RunRelaysProtocol)),
		req("base_url", str(0, 2_048, "", cleanHTTPSURL)),
		req("tls_certificate_sha256", sha256Hex),
		req("expires_at", timestamp),
	)

	relayAgent = object(req("agent_id", agentID), req("ticket", serveTicket))

	relayWorkerEnd = object(req("seat_id", runID), req("attempt_id", runID), req("hotkey", hotkey), req("ticket", serveTicket))

	relayOfferSchema = refine(object(fields(orchBase("relay_offer"), []field{
		req("run_id", runID),
		req("relay_id", runID),
		req("offer_expires_at", timestamp),
		req("expires_at", timestamp),
		opt("agents", array(relayAgent, 2, 2)),
		opt("workers", array(relayWorkerEnd, 2, 2)),
	})...), func(c *checker, path string, value any) {
		_, hasAgents := dict(value)["agents"]
		_, hasWorkers := dict(value)["workers"]
		if hasAgents == hasWorkers {
			c.fail(InvalidValue, at(path, "agents"), "a relay joins two agents or two Worker seats")
		}
		for _, ends := range []struct{ key, id, text string }{
			{"agents", "agent_id", "two different agents, in code-point order"},
			{"workers", "seat_id", "two different Worker seats, in code-point order"},
		} {
			pair := list(dict(value)[ends.key])
			if len(pair) != 2 {
				continue
			}
			first, second := dict(pair[0]), dict(pair[1])
			a, _ := first[ends.id].(string)
			b, _ := second[ends.id].(string)
			if !(a < b) {
				c.fail(InvalidValue, at(path, ends.key), ends.text)
			}
			if dict(first["ticket"])["sha256"] == dict(second["ticket"])["sha256"] {
				which := "agent"
				if ends.key == "workers" {
					which = "Worker seat"
				}
				c.fail(InvalidValue, at(atIndex(at(path, ends.key), 1), "ticket"), "one ticket per "+which)
			}
		}
	})

	relayRouteSchema = refine(object(fields(orchBase("relay_route"), []field{
		req("run_id", runID), req("relay_id", runID), req("seat_id", runID), req("attempt_id", runID),
		req("peer", object(req("seat_id", runID), req("attempt_id", runID), req("hotkey", hotkey))),
		req("runtime", runRelaysRuntime), req("ticket", laneTicketGrant),
	})...), func(c *checker, path string, value any) {
		if dict(dict(value)["peer"])["seat_id"] == dict(value)["seat_id"] {
			c.fail(InvalidValue, at(at(path, "peer"), "seat_id"), "a route joins two different seats")
		}
	})
	relayRouteAckSchema = acked(fields(ackFields("relay_route_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("relay_id", nullable(runID))}))

	relayUsageSchema = refine(object(fields(orchBase("relay_usage"), []field{
		req("run_id", runID), req("relay_id", runID), req("started_at", timestamp), req("ended_at", nullable(timestamp)),
		req("bytes", array(nonNegativeInt, 2, 2)),
	})...), func(c *checker, path string, value any) {
		started, _ := dict(value)["started_at"].(string)
		ended, ok := dict(value)["ended_at"].(string)
		if ok && ended < started {
			c.fail(InvalidValue, at(path, "ended_at"), "a relay ends after it starts")
		}
	})
	relayUsageAckSchema = acked(fields(ackFields("relay_usage_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("relay_id", nullable(runID))}))

	relayReleaseSchema = object(fields(orchBase("relay_release"), []field{
		req("run_id", runID), req("relay_id", runID),
	})...)

	relayProvisionedSchema = object(fields(orchBase("relay_provisioned"), []field{
		req("run_id", runID), req("relay_id", runID), req("provisioned_at", timestamp), req("runtime", runRelaysRuntime),
	})...)

	relayOfferRejectedSchema = object(fields(orchBase("relay_offer_rejected"), []field{
		req("run_id", runID), req("relay_id", runID), req("reason", enum(relayOfferRejectionReasons...)), req("detail", detail),
	})...)

	relayProvisionedAckSchema = acked(fields(ackFields("relay_provisioned_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("relay_id", nullable(runID))}))
	relayOfferRejectedAckSchema = acked(fields(ackFields("relay_offer_rejected_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("relay_id", nullable(runID))}))

	seatRelay = object(
		req("relay_id", runID),
		req("agent_id", agentID),
		req("runtime", runRelaysRuntime),
		req("ticket", laneTicketGrant),
	)
)
