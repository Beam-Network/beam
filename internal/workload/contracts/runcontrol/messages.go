package runcontrol

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

var (
	runAckErrorCodes = []string{"invalid_payload", "run_not_found", "run_terminal", "offer_unknown", "offer_expired",
		"seat_unknown", "stale_epoch", "key_unknown", "grant_refused", "grant_unavailable"}
	seatOfferRejectionReasons = []string{"no_capacity", "policy_refused", "runtime_unsupported", "lifetime_unsupported"}
	runLogAppendErrorCodes    = []string{"entry_invalid", "body_hash_mismatch", "signature_invalid", "plan_hash_mismatch",
		"key_unknown", "author_not_permitted", "seat_unknown", "seat_terminal", "stale_epoch", "reference_unknown",
		"idempotency_conflict", "rate_limited", "log_capacity", "run_terminal"}
	seatRefusalReasons = []string{"invalid_payload", "seat_unknown", "lifetime_unsupported", "protocol_unsupported",
		"artifact_unavailable", "resources_unavailable", "trust_level_refused", "secrets_not_supported", "policy_refused",
		"lease_expired", "runtime_unsupported", "implementation_unavailable", "model_unavailable"}

	publishRefusalReasons = []string{"invalid_payload", "seat_unknown", "artifact_unavailable", "channel_unavailable"}
	taskRefusalReasons    = []string{"invalid_payload", "seat_unknown", "seat_busy", "invocation_duplicate", "slot_unknown",
		"artifact_unavailable", "lease_expired", "deadline_passed"}

	taskAttemptRefusalReasons = []string{"invalid_payload", "seat_unknown", "slot_unknown", "artifact_unavailable",
		"lease_expired", "deadline_passed"}
	seatLeaseRefusalReasons = []string{"seat_unknown", "seat_terminal", "lease_expired"}
	seatStopReasons         = []string{"drained", "evicted", "lost", "left", "run_terminal", "replaced", "cancelled"}
	runFailureCauses        = []string{"member_lost", "authority_lost", "lease_expired", "placement_failed",
		"artifact_digest_mismatch", "artifact_unavailable", "input_unavailable", "output_unavailable", "output_invalid", "output_rejected", "transfer_failed",
		"action_exit_nonzero", "sandbox_failed", "program_protocol_error", "quorum_not_reached", "deadline_expired",
		"checkpoint_unavailable", "log_capacity", "launcher_cancelled", "cancel_forced", "internal_error", "capacity_insufficient",

		"model_unavailable"}
	runStopReasons = []string{"rounds", "metric", "clock", "wall_clock", "control", "fan_out_done", "log_capacity", "budget_cap"}
	sessionDuties  = []string{"compute", "contribute", "merge", "receive", "send", "observe", "score"}

	sessionEngineFeatures = []string{"controls", "config-versions", "data-grants", "contributions-file", FeatureSeatSocket}
	sessionFeatures       = append(append([]string{}, sessionEngineFeatures...), "progress")
)

var (
	runID         = str(1, 128, `^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	runName       = str(0, -1, `^[a-z][a-z0-9-]{0,31}$`)
	portName      = str(0, -1, `^[a-z][a-zA-Z0-9-]{0,63}$`)
	stepID        = str(0, -1, `^[a-z][a-z0-9-]{0,63}$`)
	metricName    = str(0, -1, `^[A-Za-z][A-Za-z0-9_.-]{0,63}$`, notProto)
	roomMemberID  = str(0, -1, `^btr_member_[A-Za-z0-9_-]{1,128}$`)
	actionName    = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	roomID        = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_-]{0,159}$`)
	agentID       = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_-]{0,159}$`)
	apiKeyPrefix  = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	publicationID = str(0, -1, `^btr_pub_[A-Za-z0-9_-]{1,160}$`)
	channelID     = str(0, -1, `^btr_channel_[A-Za-z0-9_-]{1,160}$`)
	hotkey        = str(1, 128, `^[A-Za-z0-9_-]+$`)
	publicKey     = str(0, -1, `^[A-Za-z0-9+/]{43}=$`)

	localityValue = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	seatLocality  = object(opt("site", localityValue), opt("region", localityValue))

	spreadKey = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

	reservationName = str(0, -1, `^[a-z][a-z0-9-]{0,31}$`)

	shardRange = refine(array(integer(0, MaxShardUnits), 2, 2), func(c *checker, path string, value any) {
		units := list(value)
		if len(units) != 2 {
			return
		}
		from, _ := numberValue(units[0])
		to, _ := numberValue(units[1])
		if from >= to || from > MaxShardUnits-1 || to < 1 {
			c.fail(InvalidValue, path, "a range [a, b) with a < b")
		}
	})

	offerShard = refine(object(req("shard", integer(0, MaxShardUnits-1)), req("range", shardRange), req("bytes", integer(0, maxSafeInteger)),
		opt("kv_bytes", integer(0, maxSafeInteger))), func(c *checker, path string, value any) {
		shard := dict(value)
		if _, named := shard["kv_bytes"]; !named {
			return
		}
		kvBytes, _ := numberValue(shard["kv_bytes"])
		bytes, _ := numberValue(shard["bytes"])
		if kvBytes > bytes {
			c.fail(InvalidValue, at(path, "kv_bytes"), "a shard's KV bytes are part of its bytes")
		}
	})

	shardIndex = integer(0, MaxShardUnits-1)
	seatParts  = array(object(
		req("shard", shardIndex),
		req("range", tuple(integer(0, MaxShardUnits-1), integer(1, MaxShardUnits))),
	), 2, MaxSeatParts)

	circuitNodeID   = str(0, -1, `^node_[A-Za-z0-9_-]{27}$`)
	circuitEndpoint = str(1, 255, `^[\x21-\x7e]+:[0-9]{1,5}$`)
	signature       = str(0, -1, `^[A-Za-z0-9+/]{86}==$`)

	publisherSignature = str(0, -1, `^[A-Za-z0-9_-]{86}$`)
	entryBase64        = str(0, (MaxEntryBytes+2)/3*4, `^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`)
	sha256Hex          = str(0, -1, `^[a-f0-9]{64}$`)
	timestamp          = str(0, -1, `^\d{4}-(0[1-9]|1[0-2])-(0[1-9]|[12]\d|3[01])T([01]\d|2[0-3]):[0-5]\d:[0-5]\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`, dayExists)

	periodStart   = str(0, -1, `^\d{4}-(0[1-9]|1[0-2])-(0[1-9]|[12]\d|3[01])T([01]\d|2[0-3]):[0-5]\d:[0-5]\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`, dayExists, onPeriodClock)
	workerID      = str(0, -1, `^[\x21-\x7e]{1,256}$`)
	detail        = nullable(str(0, 512, ""))
	packageName   = str(0, 214, `^@[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$`)
	actionVersion = str(0, 128, `^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	storageRef    = str(1, 256, `^[A-Za-z0-9][A-Za-z0-9_.:/-]*$`, notURL)
	workspacePath = str(0, 512, "", plainSegments, notReserved)
	mediaType     = str(1, 128, `^[\x20-\x7e]*$`, matches(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`))

	unitID      = str(0, -1, `^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	scoreMethod = str(0, -1, `^[A-Za-z0-9_.:-]{1,64}$`)
	permission  = str(0, 80, "")

	artifactSize  = integer(1, MaxArtifactBytes)
	round         = integer(1, maxSafeInteger)
	stepRound     = integer(0, maxSafeInteger)
	versionNumber = integer(0, maxSafeInteger)
	epoch         = positiveInt
	attempt       = integer(1, MaxAttempts)
	graceSeconds  = integer(0, MaxCancelGraceSeconds)
	scoreValue    = integer(0, 1_000_000)
	reportItem    = integer(0, MaxBatchedReports-1)

	phase            = enum("before", "round", "after")
	memberLifetime   = enum("task", "session")
	placementBackend = enum("room-members", "org-agents", "external-workers")
	trustLevel       = enum("builtin", "verified", "external")
	actionRuntime    = enum("oci", "wasi")
	transport        = enum(TransportRoomObject, TransportExchange, TransportTR)
	duty             = enum(sessionDuties...)

	nonNegativeFloat = float(0)
	runMetrics       = maxKeys(record(metricName, float(math.Inf(-1))), 0, 64, "metrics")
	versions         = maxKeys(record(runName, versionNumber), 0, 16, "state objects")
	configValues     = maxKeys(record(str(0, -1, `^[A-Za-z][A-Za-z0-9_]{0,63}$`),
		anyOf(str(0, 256, ""), float(math.Inf(-1)), boolean)), 1, 32, "config values")

	stepRefFields = []field{req("phase", phase), req("round", stepRound), req("step_id", stepID)}

	progressCount = object(req("done", nonNegativeInt), req("total", nullable(positiveInt)))

	progressMetrics = refine(record(str(0, -1, `^[a-z][a-z0-9_]{0,31}$`, notProto), float(math.Inf(-1))), func(c *checker, path string, value any) {
		count := len(dict(value))
		if count < 1 {
			c.fail(InvalidValue, path, fmt.Sprintf("progress metrics: at least 1, got %d", count))
		}
		if count > MaxProgressMetrics {
			c.fail(LimitsExceeded, path, fmt.Sprintf("progress metrics: at most %d, got %d", MaxProgressMetrics, count))
		}
	})

	seatHolder = union("kind", map[any]node{
		"room-member":  object(req("kind", literal("room-member")), req("member_id", roomMemberID), req("agent_id", agentID)),
		"org-agent":    object(req("kind", literal("org-agent")), req("agent_id", agentID)),
		"orchestrator": object(req("kind", literal("orchestrator")), req("hotkey", hotkey), req("attempt_id", runID)),
		"sdk":          object(req("kind", literal("sdk")), req("key_prefix", apiKeyPrefix)),
	})

	resourceRequest = object(
		opt("cpu_millis", positiveInt),
		req("memory_bytes", positiveInt),
		req("scratch_bytes", positiveInt),
		opt("shm_bytes", positiveInt),
		opt("gpu", object(
			req("count", integer(1, 64)),
			opt("models", array(str(1, 128, `^[\x20-\x7e]*$`), 1, 32)),
			opt("min_vram_bytes", positiveInt),
		)),
	)
)

func CircuitNodeID(publicKey ed25519.PublicKey) string {
	digest := sha256.Sum256(publicKey)
	return "node_" + base64.RawURLEncoding.EncodeToString(digest[:20])
}

func CheckSeatProvisioned(offer *SeatOffer, provisioned *SeatProvisioned) error {
	var issues []Issue
	for index, seat := range provisioned.Seats {
		if (seat.LaneKey != "") != (offer.Streams != nil) {
			issues = append(issues, Issue{Code: InvalidValue, Path: at(atIndex("seats", index), "lane_key"),
				Message: "a seat names its Worker's lane key exactly when its offer has streams"})
		}
	}
	if len(issues) > 0 {
		return &ValidationError{Issues: issues}
	}
	return nil
}

func matches(pattern string) func(string) string {
	re := regexp.MustCompile(pattern)
	return func(value string) string {
		if !re.MatchString(value) {
			return "invalid format"
		}
		return ""
	}
}

func checkStepRef(c *checker, path string, value map[string]any) {
	number, _ := numberValue(value["round"])
	if (value["phase"] == "round") != (number >= 1) {
		c.fail(InvalidValue, at(path, "round"), "round is 0 for before and after steps and from 1 inside the rounds")
	}
}

func checkUnique(c *checker, path string, values []any, what string) {
	seen := make(map[any]bool, len(values))
	for _, value := range values {
		switch typed := value.(type) {
		case int64:
			value = float64(typed)
		case nil, string, float64, bool:
		default:
			continue
		}
		if seen[value] {
			c.fail(InvalidValue, path, what+" must be unique")
			return
		}
		seen[value] = true
	}
}

func list(value any) []any {
	items, _ := value.([]any)
	return items
}

func dict(value any) map[string]any {
	values, _ := value.(map[string]any)
	return values
}

func pluck(value any, key string) []any {
	items := list(value)
	out := make([]any, len(items))
	for index, item := range items {
		out[index] = dict(item)[key]
	}
	return out
}

var (
	artifactLocation = union("kind", map[any]node{
		"room-object": object(req("kind", literal("room-object")), req("publication_id", nullable(publicationID)), req("channel_id", channelID)),
		"seat-workspace": object(req("kind", literal("seat-workspace")), req("hotkey", hotkey), req("attempt_id", runID),
			req("path", workspacePath)),

		LocationAgentHeld: object(req("kind", literal(LocationAgentHeld)), req("seat_id", runID)),
		"storage":         object(req("kind", literal("storage")), req("storage_ref", storageRef)),
	})
	artifactRef = object(
		req("sha256", sha256Hex), req("size_bytes", artifactSize), req("media_type", mediaType), req("location", artifactLocation),
	)
	artifactDigest = object(req("sha256", sha256Hex), req("size_bytes", artifactSize), req("media_type", mediaType))

	transferEndpoint = union("kind", map[any]node{
		"seat":    object(req("kind", literal("seat")), req("seat_id", runID), req("backend", placementBackend), opt("hotkey", hotkey)),
		"storage": object(req("kind", literal("storage")), req("storage_ref", storageRef)),
		"room-members": object(req("kind", literal("room-members")), req("channel_id", channelID),
			req("recipients", array(roomMemberID, 1, MaxRoomRecipients)), req("retain_seconds", integer(86_400, 2_592_000))),
	})

	transferRequestSchema = refine(object(
		req("transfer_request_id", runID),
		req("run_id", runID),
		req("artifact", artifactRef),
		req("from", transferEndpoint),
		req("to", array(transferEndpoint, 1, MaxBatch)),
		req("transport", transport),
		req("deadline_at", timestamp),
	), func(c *checker, path string, value any) {
		request := dict(value)
		from := dict(request["from"])
		checkSourceEndpoint(c, at(path, "from"), from)

		if location := dict(dict(request["artifact"])["location"]); location["kind"] == LocationAgentHeld &&
			(from["kind"] != "seat" || from["backend"] == "external-workers" || from["seat_id"] != location["seat_id"]) {
			c.fail(InvalidValue, at(at(at(path, "artifact"), "location"), "seat_id"), "an agent-held copy is sent by the agent seat holding it")
		}
		for index, end := range list(request["to"]) {
			endPath := atIndex(at(path, "to"), index)
			checkEndpoint(c, endPath, dict(end))
			if pair := transportForMaps(from, dict(end)); pair != request["transport"] {
				c.fail(TransportMismatch, endPath, fmt.Sprintf("this pair uses %s, not %v", pair, request["transport"]))
			}
		}
		if request["transport"] == TransportTR {
			checkTransferRecipients(c, at(path, "to"), list(request["to"]))
		}
	})

	deliveryRequestSchema = refine(object(
		req("transfer_request_id", runID),
		req("run_id", runID),
		req("source", object(
			req("from", transferEndpoint),
			opt("invocation_id", runID),
			opt("occurrence", object(stepRefFields...)),
			req("port", portName),
			opt("part", partSchema),
		)),
		req("to", array(transferEndpoint, 1, MaxBatch)),
		req("transport", literal(TransportTR)),
		req("deadline_at", timestamp),
	), func(c *checker, path string, value any) {
		request := dict(value)
		source := dict(request["source"])
		sourcePath := at(path, "source")
		from := dict(source["from"])
		if from["kind"] != "seat" {
			c.fail(InvalidValue, at(at(sourcePath, "from"), "kind"), "a delivery's source is its producer seat")
		} else {
			checkEndpoint(c, at(sourcePath, "from"), from)
		}
		_, invocation := source["invocation_id"]
		occurrence, hasOccurrence := source["occurrence"]
		if invocation == hasOccurrence {
			c.fail(InvalidValue, sourcePath, "a delivery's source names exactly one of invocation_id and occurrence")
		}
		if hasOccurrence {
			checkStepRef(c, at(sourcePath, "occurrence"), dict(occurrence))
		}
		part, hasPart := source["part"]
		if hasPart && !hasOccurrence {
			c.fail(InvalidValue, at(sourcePath, "part"), "a part names a scatter part of a session occurrence")
		}
		if hasPart {
			checkScatterPart(c, at(sourcePath, "part"), dict(part))
		}
		for index, end := range list(request["to"]) {
			endPath := atIndex(at(path, "to"), index)
			checkEndpoint(c, endPath, dict(end))

			if dict(end)["kind"] == "storage" {
				c.fail(InvalidValue, at(endPath, "kind"), "a delivery never goes to storage: AR asks a transfer_request once the output is reported")
				continue
			}
			if pair := transportForMaps(from, dict(end)); pair != TransportTR {
				c.fail(TransportMismatch, endPath, fmt.Sprintf("this pair uses %s, not %s", pair, TransportTR))
			}
		}
		checkTransferRecipients(c, at(path, "to"), list(request["to"]))
	})
)

func checkHeldBy(c *checker, path string, ref map[string]any, seatID, backend any) {
	location := dict(ref["location"])
	if location["kind"] != LocationAgentHeld {
		return
	}
	if backend == "external-workers" || location["seat_id"] != seatID {
		c.fail(InvalidValue, at(at(path, "location"), "seat_id"), "an agent-held copy is read by the agent seat holding it")
	}
}

func checkSeatParts(c *checker, path string, parts []any) {
	var previousShard, previousEnd float64
	for index, raw := range parts {
		part := dict(raw)
		units := list(part["range"])
		shard, _ := numberValue(part["shard"])
		var from, to float64
		if len(units) >= 2 {
			from, _ = numberValue(units[0])
			to, _ = numberValue(units[1])
		}
		if from >= to {
			c.fail(InvalidValue, at(atIndex(path, index), "range"), "a part's range is nonempty: [a, b) with a < b")
		}
		if index > 0 && (shard <= previousShard || from < previousEnd) {
			c.fail(InvalidValue, atIndex(path, index), "parts in ascending shard order, each range after the previous one")
		}
		previousShard, previousEnd = shard, to
	}
}

func partKey(output map[string]any) string {
	shard := ""
	if value, ok := output["shard"]; ok {
		shard = fmt.Sprint(value)
	}
	return fmt.Sprintf("%v#%s", output["port"], shard)
}

func checkScatterPart(c *checker, path string, part map[string]any) {
	index, _ := numberValue(part["index"])
	count, _ := numberValue(part["count"])
	if index >= count {
		c.fail(InvalidValue, at(path, "index"), "a part index is below the part count")
	}
}

func checkSourceEndpoint(c *checker, path string, end map[string]any) {
	if end["kind"] == "room-members" {
		c.fail(InvalidValue, at(path, "kind"), "room members only receive")
		return
	}
	checkEndpoint(c, path, end)
}

func checkTransferRecipients(c *checker, path string, to []any) {
	kinds := map[string]bool{}
	single := false
	for _, raw := range to {
		end := dict(raw)
		kind, _ := end["kind"].(string)
		switch {
		case kind != "seat":
			single = true
		case end["backend"] == "external-workers":
			hotkey, _ := end["hotkey"].(string)
			kind = "workers:" + hotkey
		default:
			kind = "agents"
		}
		kinds[kind] = true
	}
	if len(kinds) > 1 || (single && len(to) > 1) {
		c.fail(InvalidValue, path, "a TR transfer goes to Worker seats of one orchestrator, to agent seats, or to one storage or room-members end")
	}
}

func transportForMaps(from, to map[string]any) string {
	toEndpoint := func(end map[string]any) Endpoint {
		kind, _ := end["kind"].(string)
		backend, _ := end["backend"].(string)
		hotkey, _ := end["hotkey"].(string)
		return Endpoint{Kind: kind, Backend: backend, Hotkey: hotkey}
	}
	return TransportFor(toEndpoint(from), toEndpoint(to))
}

func checkEndpoint(c *checker, path string, end map[string]any) {
	_, named := end["hotkey"]
	if end["kind"] == "seat" && (end["backend"] == "external-workers") != named {
		c.fail(InvalidValue, at(path, "hotkey"), "a seat end names its orchestrator exactly when it is an external-workers seat")
	}
	if end["kind"] == "room-members" {
		checkUnique(c, at(path, "recipients"), list(end["recipients"]), "recipients")
	}
}

func orchBase(messageType string) []field {
	return []field{
		req("type", literal(messageType)), req("schema_version", literal(RunOrchSchemaVersion)), req("message_id", runID),
	}
}

func ackFields(messageType, version string, errorSchema node) []field {
	return []field{
		req("type", literal(messageType)), req("schema_version", literal(version)),
		req("acked_message_id", nullable(runID)), req("accepted", boolean), req("error", nullable(errorSchema)),
	}
}

func ackRules(c *checker, path string, ack map[string]any) {
	accepted, _ := ack["accepted"].(bool)
	if accepted != (ack["error"] == nil) {
		c.fail(InvalidValue, at(path, "error"), "an accepted ack has no error and a refused ack names one")
	}
	if accepted && ack["acked_message_id"] == nil {
		c.fail(InvalidValue, at(path, "acked_message_id"), "an accepted ack names the message it answers")
	}
}

func acked(fieldList []field) node {
	return refine(object(fieldList...), func(c *checker, path string, value any) { ackRules(c, path, dict(value)) })
}

var (
	runAckError = object(req("code", enum(runAckErrorCodes...)), req("detail", detail))

	seatOfferSchema = refine(object(fields(orchBase("seat_offer"), []field{
		req("run_id", runID),
		req("offer_id", runID),
		req("group_id", runID),
		req("role", runName),
		req("lifetime", memberLifetime),
		req("runtime", actionRuntime),
		req("trust_level", trustLevel),
		req("resources", resourceRequest),
		req("slots", array(object(
			req("slot", runName), req("package", packageName), req("version", actionVersion), req("artifact_sha256", sha256Hex),
		), 1, 16)),
		req("offer_expires_at", timestamp),
		req("seats", array(object(
			req("seat_id", runID), req("execution_id", runID), req("attempt_id", runID),
			req("attempt", attempt), req("rank", integer(0, MaxSeatsPerGroup-1)),
			opt("serve_ticket", serveTicket),
			opt("shard", offerShard),
			opt("head", literal(true)),
			opt("resources", resourceRequest),
		), 1, MaxSeatsPerGroup)),
		opt("serve", seatOfferServe),
		opt("streams", seatOfferStreams),
		opt("locality", object(req("same", enum("site", "region")))),
		opt("spread_key", spreadKey),
		opt("reservation", reservationName),
		opt("hub_access", literal(ModelHubAccessGrant)),
	})...), func(c *checker, path string, value any) {
		offer := dict(value)
		checkSeatOfferServe(c, path, offer)
		if _, grant := offer["hub_access"]; grant && offer["serve"] != nil {
			c.fail(InvalidValue, at(path, "hub_access"), "a serve offer reads its model with serve.hub_access: its slot binds no models")
		}

		seats := list(offer["seats"])
		if slices.ContainsFunc(seats, func(seat any) bool { _, named := dict(seat)["shard"]; return named }) {
			for index, seat := range seats {
				if _, named := dict(seat)["shard"]; !named && dict(seat)["head"] != true {
					c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "shard"), "every seat of a sharded role carries its shard")
				}
			}
		}
		checkUnique(c, at(path, "seats"), pluck(offer["seats"], "seat_id"), "seat ids")
		checkUnique(c, at(path, "seats"), pluck(offer["seats"], "attempt_id"), "attempt ids")
		checkUnique(c, at(path, "seats"), pluck(offer["seats"], "rank"), "ranks")
		checkUnique(c, at(path, "slots"), pluck(offer["slots"], "slot"), "slots")
	})

	runKeyRegisterAckSchema = acked(fields(ackFields("run_key_register_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("key_id", nullable(runID))}))

	logRelayAckSchema = refine(object(fields(ackFields("log_relay_ack", RunOrchSchemaVersion, runAckError), []field{
		req("results", array(union("appended", map[any]node{
			true: object(req("body_hash", sha256Hex), req("appended", literal(true)), req("sequence", positiveInt),
				req("duplicate", boolean)),
			false: object(req("body_hash", sha256Hex), req("appended", literal(false)),
				req("code", enum(runLogAppendErrorCodes...)), req("detail", detail)),
		}), 0, MaxAppendRecords)),
	})...), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		if accepted, _ := ack["accepted"].(bool); !accepted && len(list(ack["results"])) > 0 {
			c.fail(InvalidValue, at(path, "results"), "a refused relay appends nothing")
		}
	})

	seatProvisionedAckSchema = acked(fields(ackFields("seat_provisioned_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("offer_id", nullable(runID))}))
	seatOfferRejectedAckSchema = acked(fields(ackFields("seat_offer_rejected_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("offer_id", nullable(runID))}))

	seatCircuit = object(req("node_id", circuitNodeID), req("node_public_key", publicKey), opt("endpoint", circuitEndpoint))

	seatProvisionedSchema = refine(object(fields(orchBase("seat_provisioned"), []field{
		req("run_id", runID),
		req("offer_id", runID),
		req("provisioned_at", timestamp),
		req("seats", array(object(req("seat_id", runID), req("attempt_id", runID), req("worker_id", workerID), opt("circuit", seatCircuit),
			opt("lane_key", publicKey), opt("locality", seatLocality), opt("reachability", enum(actionrun.ReachabilityClasses...))), 1, MaxSeatsPerGroup)),
	})...), func(c *checker, path string, value any) {
		provisioned := dict(value)

		checkUnique(c, at(path, "seats"), pluck(provisioned["seats"], "seat_id"), "seat ids")

		seats := list(provisioned["seats"])
		laneSeats := slices.ContainsFunc(seats, func(seat any) bool { _, named := dict(seat)["lane_key"]; return named })
		laneKeys := map[any]any{}
		for index, seat := range seats {
			laneKey, named := dict(seat)["lane_key"]
			worker := dict(seat)["worker_id"]
			previous, seen := laneKeys[worker]
			switch {
			case laneSeats && !named:
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "lane_key"), "every lane seat names its Worker's lane key")
			case seen && previous != laneKey:
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "lane_key"), "seats on one Worker name its one lane key")
			}
			if !seen {
				laneKeys[worker] = laneKey
			}
		}

		classified := slices.ContainsFunc(seats, func(seat any) bool { _, named := dict(seat)["reachability"]; return named })
		classes := map[any]any{}
		for index, seat := range seats {
			identity, circuit := dict(seat)["circuit"]
			_, endpoint := dict(identity)["endpoint"]
			class, named := dict(seat)["reachability"]
			if class == "direct" && (!circuit || !endpoint) {
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "reachability"), "a direct Worker serves circuits: it carries its circuit identity and endpoint")
			}
			if circuit && !endpoint && class != actionrun.ReachabilityRelayOnly {
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "reachability"), "a circuit identity without an endpoint is a relay_only Worker's (item 167 (k))")
			}
			worker := dict(seat)["worker_id"]
			previous, seen := classes[worker]
			switch {
			case classified && !named:
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "reachability"), "an orchestrator reporting classes reports every seat's")
			case seen && previous != class:
				c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "reachability"), "seats on one Worker carry its one class")
			}
			if !seen {
				classes[worker] = class
			}
		}

		for index, seat := range seats {
			identity, present := dict(seat)["circuit"]
			if !present {
				continue
			}
			key, err := base64.StdEncoding.DecodeString(fmt.Sprint(dict(identity)["node_public_key"]))
			if err != nil || len(key) != ed25519.PublicKeySize {
				continue
			}
			if dict(identity)["node_id"] != CircuitNodeID(ed25519.PublicKey(key)) {
				c.fail(InvalidValue, at(at(atIndex(at(path, "seats"), index), "circuit"), "node_id"), "the node id is its node key's")
			}
		}
	})

	seatOfferRejectedSchema = object(fields(orchBase("seat_offer_rejected"), []field{
		req("run_id", runID), req("offer_id", runID), req("reason", enum(seatOfferRejectionReasons...)), req("detail", detail),
	})...)

	runKeyRegisterSchema = object(fields(orchBase("run_key_register"), []field{
		req("key_id", runID), req("public_key", publicKey), req("not_after", timestamp),
	})...)

	appendItem = object(req("body_base64", entryBase64), req("body_hash", sha256Hex), req("signature", signature))

	logRelaySchema = refine(object(fields(orchBase("log_relay"), []field{
		req("run_id", runID), req("entries", array(appendItem, 1, MaxAppendRecords)),
	})...), func(c *checker, path string, value any) {
		checkUnique(c, at(path, "entries"), pluck(dict(value)["entries"], "body_hash"), "entries")
	})
)

func hostBase(messageType string) []field {
	return []field{
		req("type", literal(messageType)), req("schema_version", literal(MemberHostSchemaVersion)),
		req("message_id", runID), req("run_id", runID),
	}
}

var (
	actionPort   = str(0, -1, `^[a-z][a-zA-Z0-9_]{0,63}$`)
	portKind     = enum("artifact", "json")
	consumedPort = object(req("port", portName), req("cardinality", enum("one", "optional", "many")),
		req("action_port", actionPort), req("kind", portKind), req("format", mediaType))
	producedPort = object(req("port", portName), req("optional", boolean),
		req("action_port", actionPort), req("kind", portKind), req("format", mediaType))

	registryArtifact = object(
		req("url", str(0, 4096, `^[\x20-\x7e]*$`, httpsURL)),
		opt("headers", maxKeys(record(str(1, 64, `^[\x20-\x7e]*$`, notProto), str(0, 1024, `^[\x20-\x7e]*$`)), 0, 8, "at most 8 headers")),
		opt("media_type", str(1, 128, `^[\x20-\x7e]*$`)),
		opt("size_bytes", positiveInt),
		opt("publisher_public_key", str(1, 1024, `^[\x20-\x7e]*$`)),
		opt("publisher_signature", str(1, 4096, `^[\x20-\x7e]*$`)),
	)
	sandbox = refine(object(
		req("runtime", actionRuntime),
		opt("oci_image", str(0, 1024, `^[\x20-\x7e]*$`)),
		opt("command", array(str(0, -1, ""), 0, 256)),
		opt("fuel", positiveInt),
	), sandboxRules)

	beamActionSandbox = object(req("runtime", literal(SandboxBeamAction)))

	codeRunDescriptor = refine(object(
		opt("entrypoint", str(1, 512, `^[\x20-\x7e]*$`)),
		req("sandbox", codeSandbox),
		req("timeout_seconds", positiveInt),
		req("registry_artifact", registryArtifact),
		req("manifest_sha256", sha256Hex),
		opt("publisher_signature", publisherSignature),
	), func(c *checker, path string, value any) {
		descriptor := dict(value)
		if _, entrypoint := descriptor["entrypoint"]; !entrypoint && dict(descriptor["sandbox"])["runtime"] == SandboxBeamAction {
			c.fail(InvalidValue, at(path, "entrypoint"), "a beam-action descriptor names its entrypoint")
		}
		checkDownload(c, path, descriptor)
	})

	memberProvidedSandbox = refine(object(
		req("runtime", literal(SandboxMemberProvided)),
		req("protocol", literal(MemberImplProtocol)),
		req("interface_id", str(0, -1, `^[\x21-\x7e]{1,124}/v(0|[1-9][0-9]{0,2})$`)),
		req("default", nullable(codeSandbox)),
		req("allow_default", boolean),
		req("validator", nullable(object(
			req("package", packageName),
			req("version", actionVersion),
			req("artifact_sha256", sha256Hex),
			req("inputs", array(actionPort, 1, 16)),
			req("descriptor", codeRunDescriptor),
		))),
	), func(c *checker, path string, value any) {
		sandbox := dict(value)
		if sandbox["allow_default"] == true && sandbox["default"] == nil {
			c.fail(InvalidValue, at(path, "allow_default"), "allow_default needs a default implementation")
		}
		if validator := dict(sandbox["validator"]); validator != nil {
			checkUnique(c, at(at(path, "validator"), "inputs"), list(validator["inputs"]), "validator inputs")
		}
	})

	seatRunDescriptor = refine(object(
		opt("entrypoint", str(1, 512, `^[\x20-\x7e]*$`)),
		req("sandbox", seatSandbox),
		req("timeout_seconds", positiveInt),
		opt("registry_artifact", registryArtifact),
		req("manifest_sha256", sha256Hex),

		opt("publisher_signature", publisherSignature),
	), func(c *checker, path string, value any) {
		descriptor := dict(value)
		sandbox := dict(descriptor["sandbox"])
		_, entrypoint := descriptor["entrypoint"]
		_, download := descriptor["registry_artifact"]
		if sandbox["runtime"] == SandboxMemberProvided {
			defaultSandbox := dict(sandbox["default"])
			if (defaultSandbox != nil) != download {
				c.fail(InvalidValue, at(path, "registry_artifact"), "a member-provided descriptor carries the default implementation's download exactly when it names a default")
			}
			if defaultSandbox == nil && entrypoint {
				c.fail(InvalidValue, at(path, "entrypoint"), "a member-provided descriptor without a default has no code to enter")
			}
			if defaultSandbox["runtime"] == SandboxBeamAction && !entrypoint {
				c.fail(InvalidValue, at(path, "entrypoint"), "a beam-action default names its entrypoint")
			}
		} else {
			if !download {
				c.fail(MissingField, at(path, "registry_artifact"), "required")
			}
			if !entrypoint && sandbox["runtime"] == SandboxBeamAction {
				c.fail(InvalidValue, at(path, "entrypoint"), "a beam-action descriptor names its entrypoint")
			}
		}
		checkDownload(c, path, descriptor)
	})

	seatSlot = object(
		req("slot", runName), req("package", packageName), req("version", actionVersion), req("artifact_sha256", sha256Hex),
		req("descriptor", seatRunDescriptor),
		req("consumes", array(consumedPort, 0, 16)), req("produces", array(producedPort, 1, 16)), req("config", inlineJSON),
		opt("models", slotModels),
	)

	sessionStep = object(req("phase", phase), req("step_id", stepID), req("slot", nullable(runName)), req("duty", duty))

	seatSession = object(
		req("protocol", literal(MemberRunProtocol)),
		req("steps", array(sessionStep, 0, 3*64)),
		req("features", array(enum(sessionEngineFeatures...), 0, len(sessionEngineFeatures))),
		req("config_version", nonNegativeInt),
	)

	seatStartSchema = refine(object(fields(hostBase("seat_start"), []field{
		req("seat_id", runID),
		req("role", runName),
		req("lifetime", memberLifetime),
		req("backend", placementBackend),
		req("holder", seatHolder),
		req("plan_hash", sha256Hex),

		req("epoch", nonNegativeInt),
		req("key_id", runID),
		req("engine_key_id", runID),
		req("object_channel_id", nullable(channelID)),
		req("permissions", array(permission, 0, 32)),
		req("slots", array(seatSlot, 1, MaxSlotsPerRole)),
		req("resources", resourceRequest),

		opt("shape", shapeContext),
		opt("secrets", array(str(0, -1, `^[A-Za-z][A-Za-z0-9_]{0,63}$`), 1, 16)),
		req("session", nullable(seatSession)),
		req("install", array(object(req("object", runName), req("version", versionNumber), req("artifact", artifactRef)), 0, 16)),
		req("log_after", nonNegativeInt),
		req("lease_expires_at", timestamp),
	})...), func(c *checker, path string, value any) {
		start := dict(value)
		if (start["lifetime"] == "session") != (start["session"] != nil) {
			c.fail(LifetimeMismatch, at(path, "session"), "a session seat carries its session block, a task seat none")
		}
		if _, secrets := start["secrets"]; secrets && start["backend"] == "external-workers" {
			c.fail(SecretsNotSupported, at(path, "secrets"), "secrets are refused on external-workers")
		}

		holderBackend := ""
		switch dict(start["holder"])["kind"] {
		case "room-member":
			holderBackend = "room-members"
		case "org-agent":
			holderBackend = "org-agents"
		case "orchestrator":
			holderBackend = "external-workers"
		}
		if holderBackend != start["backend"] {
			c.fail(InvalidValue, at(path, "holder"), fmt.Sprintf("a %v seat is held by a %v holder", start["backend"], start["backend"]))
		}
		if (start["backend"] != "external-workers") != (start["object_channel_id"] != nil) {
			c.fail(InvalidValue, at(path, "object_channel_id"), "a room-member or org-agent seat names the run's object channel, a Worker seat none")
		}
		for index, slot := range list(start["slots"]) {

			runtime := dict(dict(dict(slot)["descriptor"])["sandbox"])["runtime"]
			if runtime == SandboxBeamAction && start["backend"] == "external-workers" {
				c.fail(InvalidValue, at(atIndex(at(path, "slots"), index), "descriptor.sandbox.runtime"),
					"a Worker seat runs an OCI or WASI descriptor; beam-action is for agent seats")
			}

			for _, model := range dict(dict(slot)["models"]) {
				if dict(model)["confidential"] == true && (start["backend"] != "org-agents" || start["confidential"] != true) {
					c.fail(InvalidValue, at(atIndex(at(path, "slots"), index), "models"), "an organization model is confidential data: a confidential org-agent seat mounts it")
					break
				}
			}

			for name, model := range dict(dict(slot)["models"]) {
				model := dict(model)
				if model["source"] != "beam-hub" || model["hub_access"] != ModelHubAccessGrant {
					continue
				}
				modelPath := at(at(atIndex(at(path, "slots"), index), "models"), name)
				if start["backend"] != "external-workers" {
					c.fail(InvalidValue, at(modelPath, "hub_access"), "a model read with a run grant goes to a Worker seat")
				}
				if _, named := model["hub_authorization"]; named {
					c.fail(InvalidValue, at(modelPath, "hub_authorization"), "seat_start never carries a run grant's authorization")
				}
			}

			if runtime == SandboxMemberProvided {
				if start["backend"] != "room-members" {
					c.fail(InvalidValue, at(atIndex(at(path, "slots"), index), "descriptor.sandbox.runtime"), "a member-provided slot runs on room-member seats only")
				} else if start["lifetime"] != "task" {
					c.fail(LifetimeMismatch, at(atIndex(at(path, "slots"), index), "descriptor.sandbox.runtime"), "a member-provided slot runs on task seats only")
				}
			}
		}
		checkUnique(c, at(path, "slots"), pluck(start["slots"], "slot"), "slots")
		checkUnique(c, at(path, "install"), pluck(start["install"], "object"), "installed objects")
		for index, entry := range list(start["install"]) {
			checkHeldBy(c, at(atIndex(at(path, "install"), index), "artifact"), dict(dict(entry)["artifact"]), start["seat_id"], start["backend"])
		}
	})

	seatStopSchema = object(fields(hostBase("seat_stop"), []field{
		req("seat_id", runID), req("reason", enum(seatStopReasons...)), req("grace_seconds", graceSeconds),
	})...)

	recipients     = array(transferEndpoint, 1, MaxInvocationRecipients)
	outputDelivery = union("transport", map[any]node{
		TransportRoomObject: object(req("transport", literal(TransportRoomObject)), req("to", recipients)),
		TransportExchange:   object(req("transport", literal(TransportExchange)), req("to", recipients)),
		TransportTR:         object(req("transport", literal(TransportTR)), req("transfer_id", runID), req("to", recipients)),
	})

	outputDeliveries = array(object(req("port", portName), opt("shard", shardIndex), req("deliveries", array(outputDelivery, 0, MaxPortDeliveries))), 0, 16)

	partSchema = object(req("index", nonNegativeInt), req("count", positiveInt))

	taskInvokeSchema = refine(object(fields(hostBase("task_invoke"), stepRefFields, []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("self", transferEndpoint),
		req("invocation_id", runID),
		req("attempt", attempt),
		req("slot", runName),
		req("invoked_sequence", positiveInt),
		req("inputs", array(object(
			req("port", portName),
			req("artifacts", array(artifactRef, 1, MaxInvocationInputRefs)),
			opt("weights", array(nonNegativeFloat, 1, MaxInvocationInputRefs)),
		), 0, 16)),
		req("outputs", outputDeliveries),
		req("config", inlineJSON),
		req("context", object(
			req("member_index", nonNegativeInt),
			req("cohort_size", positiveInt),
			req("config_version", nonNegativeInt),
			opt("item", jsonValue),
			opt("part", partSchema),

			opt("shape", shapeContext),
		)),
		req("deadline_at", nullable(timestamp)),
		req("lease_expires_at", timestamp),
		opt("node_id", runID),
	})...), func(c *checker, path string, value any) {
		invoke := dict(value)
		checkStepRef(c, path, invoke)
		refs := 0
		for _, input := range list(invoke["inputs"]) {
			refs += len(list(dict(input)["artifacts"]))
		}
		if refs > MaxInvocationInputRefs {
			c.fail(LimitsExceeded, at(path, "inputs"), fmt.Sprintf("at most %d artifact refs per invocation", MaxInvocationInputRefs))
		}
		checkUnique(c, at(path, "inputs"), pluck(invoke["inputs"], "port"), "input ports")
		self := dict(invoke["self"])
		for index, raw := range list(invoke["inputs"]) {
			input := dict(raw)
			inputPath := atIndex(at(path, "inputs"), index)
			if weights, ok := input["weights"]; ok && len(list(weights)) != len(list(input["artifacts"])) {
				c.fail(InvalidValue, at(inputPath, "weights"), "one weight per artifact")
			}
			if self["kind"] == "seat" {
				for artifactIndex, artifact := range list(input["artifacts"]) {
					checkHeldBy(c, atIndex(at(inputPath, "artifacts"), artifactIndex), dict(artifact), self["seat_id"], self["backend"])
				}
			}
		}
		checkSelf(c, path, invoke)
		checkOutputDeliveries(c, path, dict(invoke["self"]), list(invoke["outputs"]))

		for index, output := range list(invoke["outputs"]) {
			if _, shard := dict(output)["shard"]; shard {
				c.fail(InvalidValue, at(atIndex(at(path, "outputs"), index), "shard"), "a task invocation's outputs are one artifact per port, never parts")
			}
		}
	})

	taskCancelSchema = refine(object(fields(hostBase("task_cancel"), []field{
		req("seat_id", runID),
		req("invocation_ids", array(runID, 1, MaxBatch)),
		req("reason", enum("step_closed", "deadline_passed", "superseded", "run_terminal", "seat_stopping")),
		req("grace_seconds", graceSeconds),
	})...), func(c *checker, path string, value any) {
		checkUnique(c, at(path, "invocation_ids"), list(dict(value)["invocation_ids"]), "invocation ids")
	})

	taskStopSchema = refine(object(fields(hostBase("task_stop"), []field{
		req("seat_id", runID),
		req("invocation_ids", array(runID, 1, MaxBatch)),
		req("deadline_at", timestamp),
	})...), func(c *checker, path string, value any) {
		checkUnique(c, at(path, "invocation_ids"), list(dict(value)["invocation_ids"]), "invocation ids")
	})

	sessionSignalSchema = refine(object(fields(hostBase("session_signal"), []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("self", transferEndpoint),
		req("frame", hostFrameSchema),
		req("artifacts", array(object(req("path", workspacePath), req("artifact", artifactRef)), 0, MaxStagedArtifacts)),
		req("outputs", outputDeliveries),
	})...), sessionSignalRules)

	transferSourceSchema = object(fields(hostBase("transfer_source"), []field{
		req("seat_id", runID),
		req("transfer_id", runID),
		req("artifact", artifactDigest),
		req("deadline_at", timestamp),
	})...)

	publishHeldSchema = refine(object(fields(hostBase("publish_held"), []field{
		req("seat_id", runID),
		req("output", actionName),
		req("artifact", artifactDigest),
		req("transfer_id", nullable(runID)),
		req("channel_id", channelID),
		req("recipients", array(roomMemberID, 1, 32)),
		req("retain_seconds", integer(86_400, 2_592_000)),
		req("deadline_at", timestamp),
	})...), func(c *checker, path string, value any) {
		checkUnique(c, at(path, "recipients"), list(dict(value)["recipients"]), "recipients")
	})

	seatAckSchema = refine(object(
		req("type", literal("seat_ack")), req("schema_version", literal(MemberHostSchemaVersion)),
		req("message_id", runID), req("acked_message_id", nullable(runID)),
		req("run_id", nullable(runID)), req("seat_id", nullable(runID)), req("accepted", boolean),
		req("error", nullable(object(req("code", enum(seatRefusalReasons...)), req("detail", detail)))),
	), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		if accepted, _ := ack["accepted"].(bool); accepted && (ack["run_id"] == nil || ack["seat_id"] == nil) {
			c.fail(InvalidValue, at(path, "seat_id"), "an accepted ack names its run and seat")
		}
	})

	taskAckSchema = refine(object(
		req("type", literal("task_ack")), req("schema_version", literal(MemberHostSchemaVersion)),
		req("message_id", runID), req("acked_message_id", nullable(runID)),
		req("run_id", nullable(runID)), req("seat_id", nullable(runID)), req("invocation_id", nullable(runID)),
		req("accepted", boolean),
		req("error", nullable(object(req("code", enum(taskRefusalReasons...)), req("detail", detail)))),
	), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		if accepted, _ := ack["accepted"].(bool); accepted && (ack["run_id"] == nil || ack["invocation_id"] == nil || ack["seat_id"] == nil) {
			c.fail(InvalidValue, at(path, "invocation_id"), "an accepted ack names its run, seat and invocation")
		}
	})

	publishHeldAckSchema = refine(object(
		req("type", literal("publish_held_ack")), req("schema_version", literal(MemberHostSchemaVersion)),
		req("message_id", runID), req("acked_message_id", nullable(runID)),
		req("run_id", nullable(runID)), req("seat_id", nullable(runID)), req("accepted", boolean),
		req("publication", nullable(object(req("publication_id", publicationID), req("channel_id", channelID)))),
		req("error", nullable(object(req("code", enum(publishRefusalReasons...)), req("detail", detail)))),
	), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		accepted, _ := ack["accepted"].(bool)
		if accepted != (ack["publication"] != nil) {
			c.fail(InvalidValue, at(path, "publication"), "an accepted ack names the publication, a refused one none")
		}
		if accepted && (ack["run_id"] == nil || ack["seat_id"] == nil) {
			c.fail(InvalidValue, at(path, "seat_id"), "an accepted ack names its run and seat")
		}
	})

	seatHeartbeatSchema = refine(object(
		req("type", literal("seat_heartbeat")), req("schema_version", literal(MemberHostSchemaVersion)),
		req("message_id", runID), req("sent_at", timestamp),
		req("seats", array(object(
			req("run_id", runID), req("seat_id", runID),
			req("status", enum("starting", "ready", "busy", "idle", "draining")),
			req("running", nullable(runID)),

			opt("relocate", literal(true)),
		), 1, MaxHeartbeatSeats)),
	), func(c *checker, path string, value any) {
		seats := list(dict(value)["seats"])
		keys := make([]any, len(seats))
		for index, seat := range seats {
			keys[index] = fmt.Sprintf("%v/%v", dict(seat)["run_id"], dict(seat)["seat_id"])
		}
		checkUnique(c, at(path, "seats"), keys, "seats")
	})

	seatProgressSchema = refine(object(fields(hostBase("seat_progress"), []field{
		req("seat_id", runID), req("sent_at", timestamp),
		opt("invocation_id", runID), opt("occurrence", object(stepRefFields...)), opt("part", partSchema),
		req("phase", enum("fetch", "compute", "deliver")),
		req("transfers", array(object(
			req("port", portName), req("direction", enum("in", "out")),
			req("done_bytes", nonNegativeInt), req("total_bytes", nullable(nonNegativeInt)),
		), 0, MaxProgressTransfers)),
		opt("steps", progressCount), opt("epochs", progressCount),
		opt("metrics", progressMetrics),
		opt("sample", object(req("step", nonNegativeInt), req("text", str(0, MaxProgressSampleChars, "")))),
	})...), func(c *checker, path string, value any) {
		progress := dict(value)
		_, invocation := progress["invocation_id"]
		occurrence, named := progress["occurrence"]
		if invocation == named {
			c.fail(InvalidValue, at(path, "occurrence"), "progress names exactly one of invocation_id and occurrence")
		}
		if named {
			checkStepRef(c, at(path, "occurrence"), dict(occurrence))
		}
		if part, ok := progress["part"]; ok {
			if !named {
				c.fail(InvalidValue, at(path, "part"), "a part names a scatter part of a session occurrence")
			}
			checkScatterPart(c, at(path, "part"), dict(part))
		}
		transfers := list(progress["transfers"])
		keys := make([]any, len(transfers))
		for index, entry := range transfers {
			transfer := dict(entry)
			keys[index] = fmt.Sprintf("%v:%v", transfer["port"], transfer["direction"])
			done, _ := numberValue(transfer["done_bytes"])
			if total, ok := numberValue(transfer["total_bytes"]); ok && done > total {
				c.fail(InvalidValue, at(atIndex(at(path, "transfers"), index), "done_bytes"), "done_bytes is at most total_bytes")
			}
		}
		checkUnique(c, at(path, "transfers"), keys, "transfer ports and directions")
		for _, counter := range []string{"steps", "epochs"} {
			count := dict(progress[counter])
			done, _ := numberValue(count["done"])
			if total, ok := numberValue(count["total"]); ok && done > total {
				c.fail(InvalidValue, at(at(path, counter), "done"), "done is at most total")
			}
		}
	})

	seatHeartbeatAckSchema = refine(object(fields(ackFields("seat_heartbeat_ack", MemberHostSchemaVersion, runAckError), []field{
		req("leases", array(union("renewed", map[any]node{
			true: object(req("run_id", runID), req("seat_id", runID), req("renewed", literal(true)),
				req("lease_expires_at", timestamp)),
			false: object(req("run_id", runID), req("seat_id", runID), req("renewed", literal(false)),
				req("reason", enum(seatLeaseRefusalReasons...))),
		}), 0, MaxHeartbeatSeats)),
	})...), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		if accepted, _ := ack["accepted"].(bool); accepted == (len(list(ack["leases"])) == 0) {
			c.fail(InvalidValue, at(path, "leases"), "an accepted ack answers every seat, a refused one renews none")
		}
	})
)

func checkSelf(c *checker, path string, message map[string]any) {
	self := dict(message["self"])
	if self["kind"] != "seat" || self["seat_id"] != message["seat_id"] {
		c.fail(InvalidValue, at(path, "self"), "self is the addressed seat")
		return
	}
	checkEndpoint(c, at(path, "self"), self)
}

func checkOutputDeliveries(c *checker, path string, self map[string]any, outputs []any) {
	keys := make([]any, len(outputs))
	for index, output := range outputs {
		keys[index] = partKey(dict(output))
	}
	checkUnique(c, at(path, "outputs"), keys, "output ports and parts")
	recipients := 0
	transferIDs := []any{}
	for index, raw := range outputs {
		deliveriesPath := at(atIndex(at(path, "outputs"), index), "deliveries")
		deliveries := list(dict(raw)["deliveries"])
		direct := []any{}
		ends := []any{}
		for deliveryIndex, rawDelivery := range deliveries {
			delivery := dict(rawDelivery)
			if delivery["transport"] == TransportTR {
				transferIDs = append(transferIDs, delivery["transfer_id"])
			} else {
				direct = append(direct, delivery["transport"])
			}
			to := list(delivery["to"])
			recipients += len(to)
			if delivery["transport"] == TransportTR {
				checkTransferRecipients(c, at(atIndex(deliveriesPath, deliveryIndex), "to"), to)
			}
			for endIndex, rawEnd := range to {
				end := dict(rawEnd)
				endPath := atIndex(at(atIndex(deliveriesPath, deliveryIndex), "to"), endIndex)
				checkEndpoint(c, endPath, end)
				switch end["kind"] {
				case "seat":
					ends = append(ends, fmt.Sprintf("seat:%v", end["seat_id"]))
				case "storage":
					ends = append(ends, fmt.Sprintf("storage:%v", end["storage_ref"]))
				default:
					members := []string{}
					for _, member := range list(end["recipients"]) {
						members = append(members, fmt.Sprint(member))
					}
					ends = append(ends, "room-members:"+strings.Join(members, ","))
				}
				if pair := transportForMaps(self, end); pair != delivery["transport"] {
					c.fail(TransportMismatch, endPath, "this pair uses "+pair)
				}
			}
		}
		checkUnique(c, deliveriesPath, direct, "room-object and exchange deliveries of a port")
		checkUnique(c, deliveriesPath, ends, "recipients of a port")
	}
	checkUnique(c, at(path, "outputs"), transferIDs, "transfer ids")
	if recipients > MaxInvocationRecipients {
		c.fail(LimitsExceeded, at(path, "outputs"), fmt.Sprintf("at most %d output recipients per message", MaxInvocationRecipients))
	}
}

type framedPath struct {
	path   string
	sha256 string
	size   int64
	at     string
}

func framePaths(path string, frame map[string]any) []framedPath {
	var paths []framedPath
	text := func(value any) string { out, _ := value.(string); return out }
	size := func(value any) int64 { number, _ := numberValue(value); return int64(number) }
	switch frame["type"] {
	case FrameStepOpen:
		for index, input := range list(frame["inputs"]) {
			for pathIndex, entry := range list(dict(input)["paths"]) {
				paths = append(paths, framedPath{text(entry), "", -1, atIndex(at(atIndex(at(path, "inputs"), index), "paths"), pathIndex)})
			}
		}
	case FrameVersionAvailable:
		paths = append(paths, framedPath{text(frame["path"]), text(frame["sha256"]), size(frame["size_bytes"]), at(path, "path")})
	case FrameMergeRequest:
		for index, raw := range list(frame["contributions"]) {
			entry := dict(raw)
			paths = append(paths, framedPath{text(entry["path"]), text(entry["sha256"]), -1, at(atIndex(at(path, "contributions"), index), "path")})
		}
	case FrameContributionObserved:
		paths = append(paths, framedPath{text(frame["path"]), text(frame["sha256"]), -1, at(path, "path")})
	case FrameDataGranted:
		for index, raw := range list(frame["grants"]) {
			grant := dict(raw)
			paths = append(paths, framedPath{text(grant["path"]), text(grant["sha256"]), size(grant["size_bytes"]), at(atIndex(at(path, "grants"), index), "path")})
		}
	}
	return paths
}

func sessionSignalRules(c *checker, path string, value any) {
	signal := dict(value)
	frame := dict(signal["frame"])
	framePath := at(path, "frame")
	if frame["type"] == FrameInit {
		c.fail(InvalidValue, at(framePath, "type"), "the host builds init from seat_start")
	}
	if _, file := frame["contributions_file"]; file && frame["type"] == FrameMergeRequest {
		c.fail(InvalidValue, at(framePath, "contributions_file"), "the engine sends a session merge its contributions inline (a session merge node takes at most 64)")
	}
	checkSelf(c, path, signal)
	outputs := list(signal["outputs"])
	checkOutputDeliveries(c, path, dict(signal["self"]), outputs)
	if len(outputs) > 0 && frame["type"] != FrameStepOpen && frame["type"] != FrameMergeRequest {
		c.fail(InvalidValue, at(path, "outputs"), "only step.open and merge.request ask for outputs")
	}
	if frame["type"] == FrameMergeRequest {
		for index, output := range outputs {
			if dict(output)["port"] != frame["object"] {
				c.fail(InvalidValue, at(atIndex(at(path, "outputs"), index), "port"), "a merge outputs its object")
			}
		}
	}

	var parts []any
	_, hasParts := frame["shards"]
	hasParts = hasParts && frame["type"] == FrameStepOpen
	if hasParts {
		parts = list(frame["shards"])
	}
	for index, raw := range outputs {
		output := dict(raw)
		shard, named := output["shard"]
		if named && !slices.ContainsFunc(parts, func(part any) bool { return sameNumber(dict(part)["shard"], shard) }) {
			c.fail(InvalidValue, at(atIndex(at(path, "outputs"), index), "shard"), "a part's deliveries name a shard of the step.open's shards")
		}
		if hasParts && (!named || output["port"] != dict(outputs[0])["port"]) {
			c.fail(InvalidValue, at(atIndex(at(path, "outputs"), index), "shard"), "a step.open with shards names the deliveries of each part, on its object port")
		}
	}
	if hasParts && len(outputs) != len(parts) {
		c.fail(InvalidValue, at(path, "outputs"), "a step.open with shards names the deliveries of every part")
	}
	staged := map[string]map[string]any{}
	for index, raw := range list(signal["artifacts"]) {
		entry := dict(raw)
		stagedPath, _ := entry["path"].(string)
		if _, seen := staged[stagedPath]; seen {
			c.fail(InvalidValue, at(atIndex(at(path, "artifacts"), index), "path"), "one artifact per path")
		}
		staged[stagedPath] = dict(entry["artifact"])
		if self := dict(signal["self"]); self["kind"] == "seat" {
			checkHeldBy(c, at(atIndex(at(path, "artifacts"), index), "artifact"), dict(entry["artifact"]), self["seat_id"], self["backend"])
		}
	}
	named := map[string]bool{}
	for _, entry := range framePaths(framePath, frame) {
		named[entry.path] = true
		artifact, ok := staged[entry.path]
		if !ok {
			c.fail(InvalidValue, entry.at, "every path the frame names has its artifact in artifacts")
			continue
		}
		size, _ := numberValue(artifact["size_bytes"])
		if (entry.sha256 != "" && artifact["sha256"] != entry.sha256) || (entry.size >= 0 && int64(size) != entry.size) {
			c.fail(InvalidValue, entry.at, "the frame names the digest and size of the artifact staged at the path")
		}
	}
	for index, raw := range list(signal["artifacts"]) {
		if stagedPath, _ := dict(raw)["path"].(string); !named[stagedPath] {
			c.fail(InvalidValue, at(atIndex(at(path, "artifacts"), index), "path"), "an artifact is staged at a path the frame names")
		}
	}
}

func codeSandbox(c *checker, path string, value any) status {
	inner := sandbox
	if dict(value)["runtime"] == SandboxBeamAction {
		inner = beamActionSandbox
	}
	if inner(c, path, value) == valid {
		return valid
	}
	return dirty
}

func seatSandbox(c *checker, path string, value any) status {
	if dict(value)["runtime"] != SandboxMemberProvided {
		return codeSandbox(c, path, value)
	}
	if memberProvidedSandbox(c, path, value) == valid {
		return valid
	}
	return dirty
}

func checkDownload(c *checker, path string, descriptor map[string]any) {
	download := dict(descriptor["registry_artifact"])
	if _, headers := download["headers"]; headers {
		c.fail(InvalidValue, at(at(path, "registry_artifact"), "headers"), "a run descriptor's download needs no request header")
	}
	_, key := download["publisher_public_key"]
	_, signed := download["publisher_signature"]
	if key || signed {
		c.fail(InvalidValue, at(at(path, "registry_artifact"), "publisher_signature"), "a run descriptor carries the publisher signature in publisher_signature, not in its download")
	}
}

var implementationEvidence = refine(object(
	req("protocol", literal(MemberImplProtocol)),
	req("kind", enum("local-command", "local-oci", "default")),
	req("implementation_id", nullable(str(0, -1, `^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`))),
	req("sha256", nullable(sha256Hex)),
	req("file_set_sha256", nullable(sha256Hex)),
	req("image_digest", nullable(sha256Hex)),
	req("fallback_reason", nullable(str(0, -1, `^[a-z][a-z0-9_]{0,63}$`))),
	req("validator", nullable(object(
		req("package", packageName),
		req("version", actionVersion),
		req("verdict", enum("accepted", "rejected")),
		req("reasons", array(str(1, 256, ""), 0, 16)),
	))),
	req("termination", nullable(enum("exited", "signaled", "timeout", "cpu_limit", "oom", "output_limit", "cancelled", "start_failed"))),
	req("exit_code", nullable(integer(-1, 255))),
), func(c *checker, path string, value any) {
	evidence := dict(value)
	kind := evidence["kind"]
	local := kind != "default"
	if local != (evidence["implementation_id"] != nil) {
		c.fail(InvalidValue, at(path, "implementation_id"), "a member's own program names its implementation_id, the default none")
	}
	if (kind == "local-command") != (evidence["sha256"] != nil) {
		c.fail(InvalidValue, at(path, "sha256"), "a local-command program names its executable's sha256")
	}
	if kind != "local-command" && evidence["file_set_sha256"] != nil {
		c.fail(InvalidValue, at(path, "file_set_sha256"), "only a local-command program has a file set")
	}
	if (kind == "local-oci") != (evidence["image_digest"] != nil) {
		c.fail(InvalidValue, at(path, "image_digest"), "a local-oci program names its image digest")
	}
	if local && evidence["fallback_reason"] != nil {
		c.fail(InvalidValue, at(path, "fallback_reason"), "a fallback reason comes with the default only")
	}
})

var pinnedOCIImage = regexp.MustCompile(`^[^\s]+@sha256:[a-f0-9]{64}$`)

func sandboxRules(c *checker, path string, value any) {
	sandbox := dict(value)
	image, hasImage := sandbox["oci_image"]
	_, hasFuel := sandbox["fuel"]
	command, hasCommand := sandbox["command"].([]any)
	if sandbox["runtime"] == "oci" {
		if text, _ := image.(string); !hasImage || !pinnedOCIImage.MatchString(text) {
			c.fail(InvalidValue, at(path, "oci_image"), "OCI actions need an image pinned by sha256 digest")
		}
		if hasFuel {
			c.fail(InvalidValue, at(path, "fuel"), "fuel applies to WASI only")
		}
	} else if hasImage || hasCommand {
		c.fail(InvalidValue, at(path, "oci_image"), "WASI actions take no OCI image or command")
	}
	commandBytes := 0
	for _, argument := range command {
		text, _ := argument.(string)
		commandBytes += len(text)
	}
	if commandBytes > actionrun.MaxSandboxCommandBytes {
		c.fail(InvalidValue, at(path, "command"), fmt.Sprintf("the command is limited to %d bytes", actionrun.MaxSandboxCommandBytes))
	}
}

func httpsURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || !strings.HasPrefix(value, "https://") {
		return "expected an https URL"
	}
	return ""
}

func frame(frameType string, shape ...[]field) node {
	return object(fields(append([][]field{{req("type", literal(frameType))}}, shape...)...)...)
}

var (
	hostFrames = map[any]node{
		FrameInit: frame(FrameInit, []field{
			req("protocol", literal(MemberRunProtocol)),
			req("run_id", runID),
			req("seat_id", runID),
			req("role", runName),
			req("permissions", array(permission, 0, 32)),
			req("steps", array(sessionStep, 0, 3*64)),
			req("features", array(enum(sessionFeatures...), 0, len(sessionFeatures))),
			req("config_path", workspacePath),
			req("config_version", nonNegativeInt),
			req("state_directory", workspacePath),
			req("output_directory", workspacePath),

			opt("seat_socket", literal(SeatSocketPath)),
		}),
		FrameVersionAvailable: frame(FrameVersionAvailable, []field{
			req("object", runName), req("version", versionNumber), req("path", workspacePath),
			req("sha256", sha256Hex), req("size_bytes", artifactSize),
		}),
		FrameStepOpen: frame(FrameStepOpen, stepRefFields, []field{
			req("slot", nullable(runName)),
			req("duty", duty),
			req("inputs", array(object(req("port", portName), req("paths", array(workspacePath, 1, MaxInlineContributions))), 0, 16)),
			req("deadline_at", nullable(timestamp)),
			req("config_version", nonNegativeInt),
			opt("item", jsonValue),
			opt("part", partSchema),

			opt("object", portName),

			opt("shards", seatParts),

			opt("context", object(req("shape", shapeContext))),
		}),
		FrameMergeRequest: frame(FrameMergeRequest, stepRefFields, []field{
			req("object", runName),
			opt("node_id", runID),
			req("base_version", versionNumber),
			req("closed_sequence", positiveInt),
			req("version", nullable(integer(1, maxSafeInteger))),
			req("contributions", array(object(
				req("contribution_sequence", positiveInt),
				opt("item", reportItem),
				req("seat_id", runID),
				req("path", workspacePath),
				req("sha256", sha256Hex),
				req("base_version", versionNumber),
				req("units", nonNegativeInt),
				req("weight", nonNegativeFloat),
			), 0, MaxInlineContributions)),
			opt("contributions_file", workspacePath),
			req("output_path", workspacePath),
		}),
		FrameStepClosed: frame(FrameStepClosed, stepRefFields, []field{
			req("outcome", enum("barrier", "quorum", "deadline", "async", "skipped", "failed")),
		}),
		FrameDataGranted: frame(FrameDataGranted, []field{
			req("clock", positiveInt),
			req("grants", array(object(
				req("grant_id", runID), req("unit_id", unitID), req("path", workspacePath),
				req("sha256", sha256Hex), req("size_bytes", artifactSize), req("units", positiveInt),
			), 1, 8)),
		}),
		FrameControl: frame(FrameControl, []field{
			req("kind", enum("pause", "resume", "drain", "config", "stop")),
			opt("config_version", nonNegativeInt),
			opt("values", configValues),
			opt("apply_at_clock", nonNegativeInt),
		}),
		FrameContributionObserved: frame(FrameContributionObserved, stepRefFields, []field{
			req("contribution_sequence", positiveInt), opt("item", reportItem), req("seat_id", runID), req("path", workspacePath),
			req("sha256", sha256Hex),
		}),
		FrameShutdown: frame(FrameShutdown, []field{
			req("reason", anyOf(enum(seatStopReasons...), enum(runStopReasons...))),
			req("grace_seconds", integer(0, 300)),
		}),
	}

	programFrames = map[any]node{
		FrameReady: frame(FrameReady, []field{req("protocol", literal(MemberRunProtocol))}),
		FrameStepResult: frame(FrameStepResult, stepRefFields, []field{

			req("outputs", array(object(req("port", portName), req("path", workspacePath), opt("shard", shardIndex)), 1, 16)),
			req("metrics", runMetrics),
			req("units", nonNegativeInt),
			req("base_version", versionNumber),

			opt("part", partSchema),
		}),
		FrameMergeResult: frame(FrameMergeResult, stepRefFields, []field{
			req("object", runName), opt("node_id", runID), req("path", workspacePath), req("metrics", runMetrics),
		}),
		FrameVersionInstalled: frame(FrameVersionInstalled, []field{req("object", runName), req("version", versionNumber)}),
		FrameScore: frame(FrameScore, []field{
			opt("phase", phase), req("step_id", stepID), req("round", stepRound), req("contribution_sequence", positiveInt),
			opt("item", reportItem), req("value", scoreValue), opt("method", scoreMethod),
		}),
		FrameMetrics: frame(FrameMetrics, []field{req("metrics", runMetrics)}),
		FrameLog: frame(FrameLog, []field{
			req("level", enum("debug", "info", "warn", "error")), req("message", str(0, 2048, `^[\x20-\x7e]*$`)),
		}),
		FrameFailed: frame(FrameFailed, []field{
			req("code", enum(runFailureCauses...)), req("message", str(0, 2048, `^[\x20-\x7e]*$`)),
		}),
	}

	hostFrameSchema    = refine(union("type", hostFrames), refineFrame)
	programFrameSchema = refine(union("type", programFrames), refineFrame)
)

const maxFanOutItemBytes = 4_096

func refineFrame(c *checker, path string, raw any) {
	value := dict(raw)
	if value["type"] == FrameInit {
		checkUnique(c, at(path, "features"), list(value["features"]), "features")
		_, socket := value["seat_socket"]
		if slicesContainsAny(list(value["features"]), FeatureSeatSocket) != socket {
			c.fail(InvalidValue, at(path, "seat_socket"), "init names the seat socket exactly when its features list seat-socket")
		}
	}
	if value["type"] == FrameStepOpen {
		paths := 0
		for _, input := range list(value["inputs"]) {
			paths += len(list(dict(input)["paths"]))
		}
		if paths > MaxInlineContributions {
			c.fail(InvalidValue, at(path, "inputs"), fmt.Sprintf("at most %d paths per step.open", MaxInlineContributions))
		}
		if item, ok := value["item"]; ok && actionrun.JSONSize(item) > maxFanOutItemBytes {
			c.fail(LimitsExceeded, at(path, "item"), "a fan-out item is at most 4 KiB")
		}
	}
	if part, ok := value["part"]; ok && (value["type"] == FrameStepOpen || value["type"] == FrameStepResult) {
		checkScatterPart(c, at(path, "part"), dict(part))
	}
	if _, ok := value["object"]; ok && value["type"] == FrameStepOpen && value["duty"] != "contribute" {
		c.fail(InvalidValue, at(path, "object"), "only a contribute duty names the gathered object")
	}
	if shards, ok := value["shards"]; ok && value["type"] == FrameStepOpen {
		if value["duty"] != "contribute" {
			c.fail(InvalidValue, at(path, "shards"), "only a contribute duty answers one part per shard")
		}
		checkSeatParts(c, at(path, "shards"), list(shards))
	}
	if value["type"] == FrameStepResult {

		outputs := list(value["outputs"])
		keys := make([]any, len(outputs))
		for index, output := range outputs {
			keys[index] = partKey(dict(output))
		}
		checkUnique(c, at(path, "outputs"), keys, "outputs")
		for index, raw := range outputs {
			output := dict(raw)
			_, named := output["shard"]
			for _, other := range outputs {
				if _, otherNamed := dict(other)["shard"]; dict(other)["port"] == output["port"] && otherNamed != named {
					c.fail(InvalidValue, at(atIndex(at(path, "outputs"), index), "shard"), "a port's output is one artifact, or one per part with its shard")
					break
				}
			}
		}
	}
	_, hasPhase := value["phase"]
	_, hasRound := value["round"]
	if hasPhase && hasRound {
		checkStepRef(c, path, value)
	} else if value["type"] == FrameScore {

		checkStepRef(c, path, map[string]any{"phase": "round", "round": value["round"]})
	}
	if _, node := value["node_id"]; value["type"] == FrameMergeRequest && (value["version"] == nil) != node {
		c.fail(InvalidValue, at(path, "version"), "a final merge names the version it publishes, an intermediate node (node_id) none")
	}
	if contributions, ok := value["contributions"].([]any); ok && value["type"] == FrameMergeRequest {
		checkUnique(c, at(path, "contributions"), sequenceItems(contributions), "contributions")
		if _, file := value["contributions_file"]; (len(contributions) > 0) == file {
			c.fail(InvalidValue, at(path, "contributions_file"), "contributions are inline or in a file, exactly one of them")
		}
	}
	if value["type"] == FrameControl {
		_, values := value["values"]
		_, version := value["config_version"]
		_, clock := value["apply_at_clock"]
		if (value["kind"] == "config") != (values && version && clock) {
			c.fail(InvalidValue, at(path, "values"), "a config control carries config_version, values and apply_at_clock, and only it")
		}
	}
	if value["type"] == FrameInit {
		checkUnique(c, at(path, "features"), list(value["features"]), "features")
	}
}

var (
	entryAuthor = union("kind", map[any]node{
		"engine": object(req("kind", literal("engine")), req("key_id", runID)),
		"member": object(
			req("kind", literal("member")),
			req("seat_id", runID),
			req("holder", union("kind", map[any]node{
				"room-member": object(req("kind", literal("room-member")), req("member_id", roomMemberID), req("agent_id", agentID)),
				"org-agent":   object(req("kind", literal("org-agent")), req("agent_id", agentID)),
				"sdk":         object(req("kind", literal("sdk")), req("key_prefix", apiKeyPrefix)),
			})),
			req("key_id", runID),
		),
		"orchestrator": object(req("kind", literal("orchestrator")), req("seat_id", runID), req("hotkey", hotkey), req("key_id", runID)),
	})

	seatIDs    = array(runID, 0, maxEpochChange)
	runFailure = object(req("code", enum(runFailureCauses...)), req("detail", detail))
	setDigest  = object(req("count", nonNegativeInt), req("digest", sha256Hex))

	runControl = union("kind", map[any]node{
		"pause":  object(req("kind", literal("pause"))),
		"resume": object(req("kind", literal("resume"))),
		"drain":  object(req("kind", literal("drain")), req("seat_id", runID)),
		"evict":  object(req("kind", literal("evict")), req("seat_id", runID)),
		"config": object(req("kind", literal("config")), req("apply_at_clock", nonNegativeInt), req("values", configValues)),
		"stop":   object(req("kind", literal("stop")), opt("apply_at_clock", nonNegativeInt)),
		"cancel": object(req("kind", literal("cancel")), req("reason", nullable(str(0, 512, "")))),
	})
)

const maxEpochChange = 256

type entryKind struct {
	authors []string
	payload node
}

var (
	engineOnly = []string{"engine"}
	seatAuthor = []string{"member", "orchestrator"}
)

func payload(fieldGroups ...[]field) node { return object(fields(fieldGroups...)...) }

var entryKinds = map[string]entryKind{
	"run.planned": {engineOnly, payload([]field{
		req("room_id", roomID),
		req("run_room", boolean),
		req("roles", record(runName, object(
			req("backend", placementBackend), req("lifetime", memberLifetime), req("min", positiveInt), req("max", positiveInt),

			opt("shards", object(req("count", integer(1, MaxShardUnits)))),
		))),
	})},
	"run.started": {engineOnly, payload([]field{req("epoch", epoch), req("seats", positiveInt)})},

	"shape.decided": {engineOnly, payload([]field{
		req("decision", integer(1, 1000)),
		req("role", runName),
		req("cause", enum("launch", "placement", "loss", "resume")),
		req("rule", enum("shape/v1")),
		req("supply", object(
			req("observed_at", timestamp),
			req("groups", array(object(
				req("source", shapeSource),
				req("model", str(1, 128, `^[\x20-\x7e]*$`)),
				req("vram_bytes", positiveInt),
				req("free", integer(1, 64)),
				req("workers", integer(1, 4096)),
			), 0, MaxShapeGroups)),
			req("truncated", nonNegativeInt),
		)),
		req("kind", shapeKind),
		req("seats", array(object(
			req("ordinal", integer(0, MaxShapeSeats-1)),
			req("gpus", integer(1, 64)),
			req("offset", integer(0, MaxReshapeGPUs-1)),
			req("group", integer(0, MaxShapeGroups-1)),
		), 1, MaxShapeSeats)),
		req("total_gpus", integer(1, MaxReshapeGPUs)),
		req("when_single", enum("inner-only", "keep-outer")),
		req("alternatives", array(object(
			req("kind", shapeKind),
			req("seats", integer(1, MaxShapeSeats)),
			req("total_gpus", integer(1, MaxReshapeGPUs)),
			req("why", str(1, 256, "")),
		), 0, 3)),
		req("from_round", round),
		req("reason", str(1, 512, "")),
	})},

	"version.adopted": {engineOnly, payload(stepRefFields, []field{
		req("object", runName),
		req("version", integer(1, maxSafeInteger)),
		req("artifact", artifactDigest),
		req("from_seat", runID),
		req("closed_sequence", positiveInt),
	})},

	"version.restored": {engineOnly, payload([]field{
		req("object", runName),
		req("version", integer(2, maxSafeInteger)),
		req("from_checkpoint", integer(1, maxSafeInteger)),
		req("artifact", artifactDigest),
		req("cause", literal("holder_lost")),
		req("lost", integer(1, maxSafeInteger)),
	})},
	"run.terminal": {engineOnly, payload([]field{
		req("status", enum("completed", "failed", "cancelled", "expired")),
		req("failure", nullable(runFailure)),
		req("versions", versions),
	})},
	"member.placed": {engineOnly, payload([]field{
		req("seat_id", runID), req("role", runName), req("lifetime", memberLifetime), req("holder", seatHolder),
		req("key_id", runID), req("public_key", publicKey), req("replaces", nullable(runID)), opt("lane_key", publicKey),

		opt("shard", integer(0, MaxShardUnits-1)), opt("range", shardRange), opt("locality", seatLocality),

		opt("reachability", enum(actionrun.ReachabilityClasses...)),

		opt("gpus", integer(1, 64)),
	})},
	"member.admitted": {engineOnly, payload([]field{req("seat_id", runID), req("epoch", epoch), req("from_round", round)})},
	"member.lost": {engineOnly, payload([]field{
		req("seat_id", runID),
		req("cause", enum(runFailureCauses...)),
		req("evidence", object(req("last_seen_at", nullable(timestamp)), req("lease_expired_at", timestamp))),
	})},
	"member.evicted": {engineOnly, payload([]field{req("seat_id", runID), req("control_sequence", positiveInt)})},
	"epoch.bumped": {engineOnly, payload([]field{
		req("epoch", epoch), req("admitted", seatIDs), req("removed", seatIDs), req("members", setDigest),
	})},
	"round.opened": {engineOnly, payload([]field{req("round", round), req("config_version", nonNegativeInt), req("clock", nonNegativeInt)})},
	"round.closed": {engineOnly, payload([]field{
		req("round", round), req("outcome", enum("completed", "skipped")), req("versions", versions),
	})},
	"step.opened": {engineOnly, payload(stepRefFields, []field{
		req("epoch", epoch), req("expected", setDigest), req("deadline_at", nullable(timestamp)), req("base_versions", versions),
	})},
	"step.closed": {engineOnly, payload(stepRefFields, []field{
		req("outcome", enum("barrier", "quorum", "deadline", "async", "skipped", "failed")),
		req("admitted", object(req("count", nonNegativeInt), req("through_sequence", positiveInt), req("digest", sha256Hex))),
		req("refused", nonNegativeInt),
	})},
	"quorum.reached": {engineOnly, payload(stepRefFields, []field{
		req("count", positiveInt), req("required", positiveInt), req("at_sequence", positiveInt),
	})},
	"deadline.passed": {engineOnly, payload(stepRefFields, []field{
		req("count", nonNegativeInt), req("required", positiveInt), req("on_below", enum("merge", "skip", "fail")),
	})},
	"tasks.invoked": {engineOnly, payload(stepRefFields, []field{
		req("invocations", array(object(
			req("invocation_id", runID), req("seat_id", runID), req("slot", runName), req("attempt", attempt),
			req("inputs_digest", sha256Hex), req("deadline_at", nullable(timestamp)),
		), 1, MaxEntryItems)),
	})},
	"task.refused": {engineOnly, payload(stepRefFields, []field{
		req("invocation_id", runID), req("seat_id", runID), req("attempt", attempt),
		req("code", enum(taskAttemptRefusalReasons...)), req("detail", detail),
	})},
	"data.granted": {engineOnly, payload([]field{
		req("clock", positiveInt),
		req("grants", array(object(
			req("grant_id", runID), req("unit_id", unitID), req("seat_id", runID), req("units", positiveInt),
			req("lease_expires_at", timestamp),
		), 1, MaxEntryItems)),
	})},
	"checkpoint.durable": {engineOnly, payload([]field{
		req("object", runName), req("version", versionNumber), req("artifact", artifactDigest),
		req("destination", storageRef), req("transfer_id", runID),
	})},
	"stop.reached": {engineOnly, payload([]field{
		req("reason", enum(runStopReasons...)), req("round", nonNegativeInt), req("clock", nonNegativeInt),
		req("control_sequence", nullable(positiveInt)),
	})},
	"control.requested": {engineOnly, payload([]field{
		req("control_id", runID), req("control", runControl),
		req("requested_by", str(0, -1, `^(key|studio|service):[A-Za-z0-9_-]{1,128}$`)),
	})},
	"control.applied": {engineOnly, payload([]field{
		req("control_sequence", positiveInt), req("round", nonNegativeInt), req("clock", nonNegativeInt),
	})},

	EntryMemberReady: {seatAuthor, payload([]field{
		req("seat_id", runID), req("protocol", nullable(literal(MemberRunProtocol))), req("installed", versions),
	})},
	EntryMemberLeft: {seatAuthor, payload([]field{

		req("seat_id", runID), req("reason", enum("drained", "stopped", "failed", "capacity_reclaimed")), req("failure", nullable(runFailure)),
	})},
	EntryMemberHeartbeat: {seatAuthor, payload([]field{
		req("seat_id", runID), req("status", enum("ready", "busy", "idle", "draining")),
	})},
	EntryTaskCompleted: {seatAuthor, payload(stepRefFields, []field{
		req("invocation_id", runID),
		req("seat_id", runID),
		req("outputs", array(object(req("port", portName), req("artifact", artifactDigest)), 0, 16)),
		req("metrics", runMetrics),
		req("units", nonNegativeInt),
		req("wall_seconds", nonNegativeFloat),
		opt("implementation", implementationEvidence),
	})},
	EntryTaskFailed: {seatAuthor, payload(stepRefFields, []field{
		req("invocation_id", runID),
		req("seat_id", runID),
		req("failure", object(req("code", enum(runFailureCauses...)), req("detail", detail), req("retryable", boolean))),
		req("wall_seconds", nonNegativeFloat),
		opt("implementation", implementationEvidence),
	})},
	EntryContributionPublished: {seatAuthor, payload(stepRefFields, []field{
		req("seat_id", runID),

		opt("artifact", artifactDigest),
		opt("parts", contributionParts),
		req("base_version", versionNumber),
		req("units", nonNegativeInt),
		req("metrics", runMetrics),
		req("grant_ids", array(runID, 0, MaxBatch)),
	})},
	EntryOutputsPublished: {seatAuthor, payload(stepRefFields, []field{
		req("seat_id", runID),
		req("slot", nullable(runName)),
		req("duty", enum("compute", "merge", "receive", "send", "observe", "score")),
		opt("part", partSchema),
		req("outputs", array(object(req("port", portName), req("artifact", artifactDigest)), 1, 16)),
		req("metrics", runMetrics),
		req("units", nonNegativeInt),
		req("base_version", versionNumber),
	})},
	EntryVersionPublished: {seatAuthor, payload(stepRefFields, []field{
		req("seat_id", runID),
		req("object", runName),
		req("version", integer(1, maxSafeInteger)),
		req("artifact", artifactDigest),
		req("closed_sequence", nullable(positiveInt)),
	})},
	EntryVersionInstalled: {seatAuthor, payload([]field{req("seat_id", runID), req("object", runName), req("version", versionNumber)})},
	EntryMetric:           {seatAuthor, payload([]field{req("seat_id", runID), req("round", nonNegativeInt), req("metrics", runMetrics)})},
	EntryScoreSubmitted: {seatAuthor, payload([]field{
		req("seat_id", runID),
		req("step_id", stepID),
		req("round", stepRound),
		req("scores", array(object(req("contribution_sequence", positiveInt), opt("item", reportItem), req("value", scoreValue)), 1, MaxBatch)),
		req("method", nullable(scoreMethod)),

		opt("phase", phase),
	})},
	EntryMergeCompleted: {seatAuthor, payload(stepRefFields, []field{
		req("seat_id", runID), req("node_id", runID), req("artifact", artifactDigest), req("metrics", runMetrics),
	})},
	EntryContributionDropped: {seatAuthor, payload(stepRefFields, []field{
		req("seat_id", runID),
		opt("node_id", runID),
		req("contribution_sequence", positiveInt),
		opt("item", reportItem),
		req("contributor", runID),
		req("cause", enum(DropInputUnavailable)),
		req("detail", str(0, MaxDropDetail, "")),
	})},
	EntryStreamReceipts: {seatAuthor, streamReceiptsPayload},
	EntryCloneExported:  {seatAuthor, cloneExportedPayload},
	EntryCloneImported:  {seatAuthor, cloneImportedPayload},
	EntryStreamExported: {seatAuthor, streamExportedPayload},
	EntryReportsBatched: {[]string{"orchestrator"}, payload(stepRefFields, []field{
		req("seat_id", runID), req("items", array(batchedReportItem, 1, MaxBatchedReports)),
	})},
}

func entryVariant(kind string, entry entryKind) node {
	return object(
		req("schema_version", literal(RunLogSchemaVersion)),
		req("run_id", runID),
		req("plan_hash", sha256Hex),
		req("entry_id", runID),
		req("author", entryAuthor),
		req("epoch", nonNegativeInt),
		req("authored_at", timestamp),
		req("kind", literal(kind)),
		req("payload", entry.payload),
	)
}

var entrySchema = func() node {
	variants := make(map[any]node, len(entryKinds))
	for kind, entry := range entryKinds {
		variants[kind] = entryVariant(kind, entry)
	}
	return refine(union("kind", variants), entryRules)
}()

func entryRules(c *checker, path string, raw any) {
	entry := dict(raw)
	kind, _ := entry["kind"].(string)
	rules := entryKinds[kind]
	author := dict(entry["author"])
	permitted := false
	for _, allowed := range rules.authors {
		if author["kind"] == allowed {
			permitted = true
		}
	}
	if !permitted {
		c.fail(AuthorNotPermitted, at(path, "author.kind"), fmt.Sprintf("%s is appended by %v, not %v", kind, rules.authors, author["kind"]))
	}
	body := dict(entry["payload"])
	if permitted && author["kind"] != "engine" && body["seat_id"] != author["seat_id"] {
		c.fail(AuthorNotPermitted, at(path, "payload.seat_id"), "a seat appends entries about itself only")
	}
	payloadPath := at(path, "payload")
	if _, ok := body["phase"]; ok {
		checkStepRef(c, payloadPath, body)
	} else if kind == EntryScoreSubmitted {
		checkStepRef(c, payloadPath, map[string]any{"phase": "round", "round": body["round"]})
	}
	switch kind {
	case "shape.decided":
		checkShapeDecided(c, payloadPath, body)
	case "member.placed":
		if dict(body["holder"])["kind"] == "sdk" {
			c.fail(InvalidValue, at(payloadPath, "holder"), "an SDK seat is attached (member.attached), never placed")
		}
		if _, laneKey := body["lane_key"]; laneKey && dict(body["holder"])["kind"] != "orchestrator" {
			c.fail(InvalidValue, at(payloadPath, "lane_key"), "a lane key is a Worker seat's: an agent seat signs its receipts with its seat key")
		}
		if _, reachability := body["reachability"]; reachability && dict(body["holder"])["kind"] != "orchestrator" {
			c.fail(InvalidValue, at(payloadPath, "reachability"), "a reachability class is a Worker seat's: an agent dials out through its own carriers")
		}
		_, shard := body["shard"]
		if _, units := body["range"]; shard != units {
			c.fail(InvalidValue, at(payloadPath, "range"), "a sharded seat names its shard and its range, and only a sharded seat")
		}
	case "epoch.bumped":
		changed := append(append([]any{}, list(body["admitted"])...), list(body["removed"])...)
		checkUnique(c, at(payloadPath, "admitted"), changed, "seats")
		if len(changed) == 0 {
			c.fail(InvalidValue, payloadPath, "an epoch bump admits or removes a seat")
		}
		if len(changed) > maxEpochChange {
			c.fail(InvalidValue, payloadPath, fmt.Sprintf("at most %d seats change per bump", maxEpochChange))
		}
	case EntryMemberLeft:
		if body["reason"] == "capacity_reclaimed" {
			if author["kind"] != "orchestrator" {
				c.fail(InvalidValue, at(payloadPath, "reason"), "an orchestrator reclaims its Worker seats' capacity, no member")
			}
			if body["failure"] != nil {
				c.fail(InvalidValue, at(payloadPath, "failure"), "a reclaimed seat names no failure: its orchestrator stopped it")
			}
		}
	case "run.terminal":
		if (body["status"] == "failed") != (body["failure"] != nil) {
			c.fail(InvalidValue, at(payloadPath, "failure"), "a failed run names its failure, and only a failed run")
		}
	case "run.planned":
		roles := dict(body["roles"])
		for _, role := range sortedKeys(roles) {
			bounds := dict(roles[role])
			low, _ := numberValue(bounds["min"])
			high, _ := numberValue(bounds["max"])
			if low > high {
				c.fail(InvalidValue, at(at(at(payloadPath, "roles"), role), "min"), "min is at most max")
			}
		}
	case "tasks.invoked":
		checkUnique(c, at(payloadPath, "invocations"), pluck(body["invocations"], "invocation_id"), "invocation ids")
	case "data.granted":
		checkUnique(c, at(payloadPath, "grants"), pluck(body["grants"], "grant_id"), "grant ids")
	case "version.restored":
		if number(body["version"]) != number(body["lost"])+1 {
			c.fail(InvalidValue, at(payloadPath, "version"), "the restored version is the next after the lost one")
		}
		if number(body["from_checkpoint"]) > number(body["lost"]) {
			c.fail(InvalidValue, at(payloadPath, "from_checkpoint"), "a checkpoint of a version up to the lost one")
		}
	case "stop.reached":
		if (body["reason"] == "control") != (body["control_sequence"] != nil) {
			c.fail(InvalidValue, at(payloadPath, "control_sequence"), "a control stop names its control entry, and only it")
		}
	case EntryContributionPublished:
		checkContributionParts(c, payloadPath, body)
	case EntryTaskCompleted, EntryOutputsPublished:
		checkUnique(c, at(payloadPath, "outputs"), pluck(body["outputs"], "port"), "output ports")
		if part, ok := body["part"]; ok && kind == EntryOutputsPublished {
			checkScatterPart(c, at(payloadPath, "part"), dict(part))
		}
	case EntryScoreSubmitted:
		checkUnique(c, at(payloadPath, "scores"), sequenceItems(list(body["scores"])), "scored contributions")
	case EntryStreamReceipts:
		streamReceiptsRules(c, payloadPath, body, author["kind"], permitted)
	case EntryCloneExported, EntryCloneImported:
		cloneEntryRules(c, payloadPath, kind, body)
	case EntryStreamExported:
		streamExportedRules(c, payloadPath, body)
	case EntryReportsBatched:
		items := list(body["items"])
		if len(items) == 0 || dict(items[0])["seat_id"] != body["seat_id"] {
			c.fail(AuthorNotPermitted, at(payloadPath, "items.0.seat_id"), "the first item is the author's seat")
		}
		keys := make([]any, len(items))
		for index, raw := range items {
			item := dict(raw)
			if item["kind"] == EntryContributionPublished {
				checkContributionParts(c, atIndex(at(payloadPath, "items"), index), item)
			}
			invocation, _ := item["invocation_id"].(string)
			keys[index] = fmt.Sprintf("%v:%v:%s", item["kind"], item["seat_id"], invocation)
		}
		checkUnique(c, at(payloadPath, "items"), keys, "reported items")
	}
}

var contributionParts = array(object(req("shard", shardIndex), req("artifact", artifactDigest)), 2, MaxSeatParts)

func checkContributionParts(c *checker, path string, contribution map[string]any) {
	_, artifact := contribution["artifact"]
	_, parts := contribution["parts"]
	if artifact == parts {
		c.fail(InvalidValue, at(path, "artifact"), "a contribution is one artifact or one per part, exactly one of them")
	}
	entries := list(contribution["parts"])
	for index := 1; index < len(entries); index++ {
		shard, _ := numberValue(dict(entries[index])["shard"])
		previous, _ := numberValue(dict(entries[index-1])["shard"])
		if shard <= previous {
			c.fail(InvalidValue, at(atIndex(at(path, "parts"), index), "shard"), "parts in ascending shard order")
		}
	}
}

func sequenceItems(values []any) []any {
	keys := make([]any, len(values))
	for index, raw := range values {
		value := dict(raw)
		item := ""
		if number, ok := value["item"]; ok {
			item = fmt.Sprint(number)
		}
		keys[index] = fmt.Sprintf("%v.%s", value["contribution_sequence"], item)
	}
	return keys
}

var batchedReportItem = union("kind", map[any]node{
	EntryTaskCompleted: object(
		req("kind", literal(EntryTaskCompleted)),
		req("invocation_id", runID),
		req("seat_id", runID),
		req("outputs", array(object(req("port", portName), req("artifact", artifactDigest)), 0, 16)),
		req("metrics", runMetrics),
		req("units", nonNegativeInt),
		req("wall_seconds", nonNegativeFloat),
	),
	EntryTaskFailed: object(
		req("kind", literal(EntryTaskFailed)),
		req("invocation_id", runID),
		req("seat_id", runID),
		req("failure", object(req("code", enum(runFailureCauses...)), req("detail", detail), req("retryable", boolean))),
		req("wall_seconds", nonNegativeFloat),
	),
	EntryContributionPublished: object(
		req("kind", literal(EntryContributionPublished)),
		req("seat_id", runID),
		opt("artifact", artifactDigest),
		opt("parts", contributionParts),
		req("base_version", versionNumber),
		req("units", nonNegativeInt),
		req("metrics", runMetrics),
		req("grant_ids", array(runID, 0, MaxEntryItems)),
	),
})

var recordSchema = object(
	req("sequence", positiveInt),
	req("previous_hash", sha256Hex),
	req("recorded_at", timestamp),
	req("body_base64", entryBase64),
	req("body_hash", sha256Hex),
	req("signature", signature),
	req("record_hash", sha256Hex),
)
