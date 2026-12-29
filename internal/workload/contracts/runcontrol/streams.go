package runcontrol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const (
	FeatureSeatSocket = "seat-socket"

	SeatSocketPath     = ".beam/seat.sock"
	RunDirectorySchema = "run-directory/v1"

	DirectoryMediaType = "application/vnd.beam.run-directory.v1+json"

	MaxDirectorySeats = 10_000
	MaxDirectoryBytes = 33_554_432
	MaxSeatGrants     = 544
	MaxShardUnits     = 4_096

	MaxSeatParts    = 16
	MaxStreamGroups = 16

	ReceiptsPeriodSeconds = 60
	EntryStreamReceipts   = "stream.receipts"
	StreamDirOut          = "out"
	StreamDirIn           = "in"
)

var RunStreamCarriers = []string{"in-host", "circuit", "worker-tls", "peer", "relay"}

type RunDirectory struct {
	Schema string           `json:"schema"`
	RunID  string           `json:"run_id"`
	Epoch  int64            `json:"epoch"`
	Shards map[string]int64 `json:"shards"`
	Seats  []DirectorySeat  `json:"seats"`
}

type DirectorySeat struct {
	SeatID string            `json:"seat_id"`
	Role   string            `json:"role"`
	Shard  *int64            `json:"shard"`
	Range  *[2]int64         `json:"range"`
	Groups map[string]string `json:"groups"`
	Labels DirectoryLabels   `json:"labels"`
	Holder string            `json:"holder"`
}

type DirectoryLabels struct {
	Orchestrator string `json:"orchestrator,omitempty"`
	Site         string `json:"site,omitempty"`
	Region       string `json:"region,omitempty"`
	Agent        string `json:"agent,omitempty"`
	Room         string `json:"room,omitempty"`
}

type PairGrant struct {
	Type        string `json:"type"`
	RunID       string `json:"run_id"`
	Epoch       int64  `json:"epoch"`
	Lane        string `json:"lane"`
	FromSeat    string `json:"from_seat"`
	ToSeat      string `json:"to_seat"`
	Carrier     string `json:"carrier"`
	NotAfter    string `json:"not_after"`
	EngineKeyID string `json:"engine_key_id"`
	Signature   string `json:"signature"`
}

type SeatStreams struct {
	HostHeader
	SeatID      string           `json:"seat_id"`
	Epoch       int64            `json:"epoch"`
	Directory   DirectoryRef     `json:"directory"`
	Grants      []PairGrant      `json:"grants"`
	LaneTickets []SeatLaneTicket `json:"lane_tickets,omitempty"`
	LanePeers   []SeatLanePeer   `json:"lane_peers,omitempty"`
	Relays      []SeatRelay      `json:"relays,omitempty"`
}

type DirectoryRef struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MediaType string `json:"media_type"`
	URL       string `json:"url"`
}

type SeatLaneTicket struct {
	SeatID    string          `json:"seat_id"`
	AttemptID string          `json:"attempt_id"`
	Ticket    LaneTicketGrant `json:"ticket"`
}

type LaneTicketGrant struct {
	TicketID  string `json:"ticket_id"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

type SeatLanePeer struct {
	SeatID    string      `json:"seat_id"`
	Host      string      `json:"host"`
	PublicKey string      `json:"public_key"`
	Ticket    ServeTicket `json:"ticket"`
}

func SeatDirectoryIssues(message SeatStreams, data []byte) (*RunDirectory, []Issue) {
	var issues []Issue
	add := func(path, text string) { issues = append(issues, Issue{Code: InvalidValue, Path: path, Message: text}) }
	sum := sha256.Sum256(data)
	if int64(len(data)) != message.Directory.SizeBytes || hex.EncodeToString(sum[:]) != message.Directory.SHA256 {
		add("directory", "the bytes the directory ref names (SHA-256 and size)")
		return nil, issues
	}
	tree, err := parseJSONTree(data)
	if err != nil {
		add("directory", "a JSON object")
		return nil, issues
	}
	check := &checker{zodPaths: true}
	runDirectory(check, "directory", tree)
	if len(check.issues) > 0 {
		for _, issue := range check.issues {
			add(issue.Path, issue.Message)
		}
		return nil, issues
	}
	encoded, err := marshalJSON(tree)
	if err != nil {
		add("directory", "a JSON object")
		return nil, issues
	}
	var directory RunDirectory
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&directory); err != nil {
		add("directory", "a run-directory/v1 object")
		return nil, issues
	}
	if canonical, err := JCS(data); err != nil || !bytes.Equal(canonical, data) {
		add("directory", "the JCS bytes of the directory")
	}
	if directory.RunID != message.RunID {
		add("directory.run_id", "the directory of this run")
	}
	if directory.Epoch != message.Epoch {
		add("directory.epoch", "the directory of the message's epoch")
	}
	var self *DirectorySeat
	seats := make(map[string]bool, len(directory.Seats))
	for index := range directory.Seats {
		seats[directory.Seats[index].SeatID] = true
		if self == nil && directory.Seats[index].SeatID == message.SeatID {
			self = &directory.Seats[index]
		}
	}
	if self == nil {
		add("seat_id", "a seat of the directory")
	}
	for index, grant := range message.Grants {
		if !seats[grant.FromSeat] || !seats[grant.ToSeat] {
			add(atIndex("grants", index), "a pair of seats of the directory")
		}
	}
	if self != nil && self.Holder == "orchestrator" && len(message.LaneTickets) > 0 {
		add("lane_tickets", "a Worker seat gets lane_peers, not lane_tickets")
	}
	if self != nil && self.Holder != "orchestrator" && len(message.LanePeers) > 0 {
		add("lane_peers", "an agent seat gets lane_tickets, not lane_peers")
	}
	if self != nil && self.Holder == "orchestrator" && len(message.Relays) > 0 {
		add("relays", "a relay joins two agents: a Worker seat gets no relays")
	}
	return &directory, issues
}

func (directory RunDirectory) LaneDirectory() LaneDirectory {
	lanes := LaneDirectory{Shards: make(map[string]int, len(directory.Shards))}
	for role, count := range directory.Shards {
		lanes.Shards[role] = int(count)
	}
	for _, seat := range directory.Seats {
		var shard *int
		if seat.Shard != nil {
			value := int(*seat.Shard)
			shard = &value
		}
		lanes.Seats = append(lanes.Seats, LaneSeat{SeatID: seat.SeatID, Role: seat.Role, Shard: shard, Groups: seat.Groups})
	}
	return lanes
}

type StreamReceiptRow struct {
	SeatID    string `json:"seat_id"`
	Lane      string `json:"lane"`
	Peer      string `json:"peer"`
	Dir       string `json:"dir"`
	Frames    int64  `json:"frames"`
	Bytes     int64  `json:"bytes"`
	Units     int64  `json:"units"`
	Lost      int64  `json:"lost"`
	ChainHead string `json:"chain_head"`
}

type ReceiptsPeriod struct {
	StartedAt string `json:"started_at"`
	Seconds   int64  `json:"seconds"`
}

type ReceiptsBatch struct {
	MerkleRoot string         `json:"merkle_root"`
	Artifact   ArtifactDigest `json:"artifact"`
}

type StreamReceipts struct {
	SeatID string             `json:"seat_id"`
	Round  *int64             `json:"round,omitempty"`
	Period *ReceiptsPeriod    `json:"period,omitempty"`
	Lanes  []StreamReceiptRow `json:"lanes"`
	Batch  ReceiptsBatch      `json:"batch"`
}

func tuple(items ...node) node {
	return func(c *checker, path string, value any) status {
		entries, ok := value.([]any)
		if !ok {
			return typeError(c, path, value, "expected an array")
		}
		if len(entries) < len(items) {
			c.fail(InvalidValue, path, fmt.Sprintf("%d entries, expected %d", len(entries), len(items)))
			return aborted
		}
		result := valid
		if len(entries) > len(items) {
			c.fail(InvalidValue, path, fmt.Sprintf("%d entries, expected %d", len(entries), len(items)))
			result = dirty
		}
		for index, item := range items {
			result = max2(result, item(c, atIndex(path, index), entries[index]))
		}
		return result
	}
}

var (
	directoryInstance   = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	directoryLabelValue = str(0, -1, `^[a-f0-9]{32}$`)

	directorySeat = refine(object(
		req("seat_id", runID),
		req("role", runName),
		req("shard", nullable(integer(0, MaxShardUnits-1))),
		req("range", nullable(tuple(nonNegativeInt, positiveInt))),
		req("groups", record(runName, directoryInstance)),
		req("labels", object(
			opt("orchestrator", directoryLabelValue),
			opt("site", directoryLabelValue),
			opt("region", directoryLabelValue),
			opt("agent", directoryLabelValue),
			opt("room", directoryLabelValue),
		)),

		req("holder", enum("org-agent", "room-member", "orchestrator", "sdk")),
	), func(c *checker, path string, value any) {
		seat := dict(value)
		if (seat["shard"] == nil) != (seat["range"] == nil) {
			c.fail(InvalidValue, at(path, "range"), "a range exactly with a shard")
		}
		if bounds := list(seat["range"]); len(bounds) >= 2 {
			low, _ := numberValue(bounds[0])
			high, _ := numberValue(bounds[1])
			if low >= high {
				c.fail(InvalidValue, at(path, "range"), "a range [a, b) with a < b")
			}
		}
		if len(dict(seat["groups"])) > MaxStreamGroups {
			c.fail(InvalidValue, at(path, "groups"), fmt.Sprintf("at most %d groups", MaxStreamGroups))
		}
	})

	runDirectory = refine(object(
		req("schema", literal(RunDirectorySchema)),
		req("run_id", runID),
		req("epoch", epoch),
		req("shards", record(runName, integer(1, MaxShardUnits))),
		req("seats", array(directorySeat, 0, MaxDirectorySeats)),
	), func(c *checker, path string, value any) {
		directory := dict(value)
		seats := list(directory["seats"])
		checkUnique(c, at(path, "seats"), pluck(seats, "seat_id"), "seat ids")
		shards := dict(directory["shards"])
		for index, raw := range seats {
			seat := dict(raw)
			role, _ := seat["role"].(string)
			count, sharded := shards[role]
			seatPath := atIndex(at(path, "seats"), index)
			shard, hasShard := numberValue(seat["shard"])
			limit, _ := numberValue(count)
			if !sharded && seat["shard"] != nil {
				c.fail(InvalidValue, at(seatPath, "shard"), "role "+role+" has no shards")
			}
			if sharded && (!hasShard || shard >= limit) {
				c.fail(InvalidValue, at(seatPath, "shard"), fmt.Sprintf("a shard of role %s: 0..%v", role, limit-1))
			}
			if index > 0 {
				if previous, _ := dict(seats[index-1])["role"].(string); previous > role {
					c.fail(InvalidValue, at(seatPath, "role"), "seats by role in code-point order of names")
				}
			}
		}
	})

	pairGrant = object(
		req("type", literal("pair_grant")),
		req("run_id", runID),
		req("epoch", epoch),
		req("lane", runName),
		req("from_seat", runID),
		req("to_seat", runID),
		req("carrier", enum(RunStreamCarriers...)),
		req("not_after", timestamp),
		req("engine_key_id", runID),
		req("signature", signature),
	)

	laneTicketGrant = object(req("ticket_id", runID), req("token", str(0, -1, `^[A-Za-z0-9_-]{43}$`)), req("expires_at", timestamp))

	seatLaneTicket = object(
		req("seat_id", runID),
		req("attempt_id", runID),
		req("ticket", laneTicketGrant),
	)

	seatLanePeer = object(
		req("seat_id", runID),
		req("host", agentID),
		req("public_key", publicKey),
		req("ticket", serveTicket),
	)

	directoryURL = refine(str(0, 2_048, ""), func(c *checker, path string, value any) {
		if problem := directoryURLProblem(value.(string)); problem != "" {
			c.fail(InvalidValue, path, problem)
		}
	})

	directoryRef = object(
		req("sha256", sha256Hex),
		req("size_bytes", integer(1, MaxDirectoryBytes)),
		req("media_type", literal(DirectoryMediaType)),
		req("url", directoryURL),
	)

	seatStreamsSchema = refine(object(fields(hostBase("seat_streams"), []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("directory", directoryRef),
		req("grants", array(pairGrant, 0, MaxSeatGrants)),
		opt("lane_tickets", array(seatLaneTicket, 1, MaxStreamDegree)),
		opt("lane_peers", array(seatLanePeer, 1, MaxStreamDegree)),
		opt("relays", array(seatRelay, 1, MaxStreamDegree)),
	})...), func(c *checker, path string, value any) {
		message := dict(value)
		grants := list(message["grants"])
		pairs := make([]any, len(grants))
		workerTLS := map[any]bool{}
		relayed := false
		for index, raw := range grants {
			grant := dict(raw)
			grantPath := atIndex(at(path, "grants"), index)
			if grant["run_id"] != message["run_id"] || !sameNumber(grant["epoch"], message["epoch"]) {
				c.fail(InvalidValue, at(grantPath, "epoch"), "a grant of this run and epoch")
			}
			if grant["from_seat"] != message["seat_id"] && grant["to_seat"] != message["seat_id"] {
				c.fail(InvalidValue, grantPath, "a grant of a pair of the seat")
			}
			pairs[index] = fmt.Sprintf("%v\n%v\n%v", grant["lane"], grant["from_seat"], grant["to_seat"])
			if grant["carrier"] == "relay" {
				relayed = true
			}
			if grant["carrier"] == "worker-tls" {
				if grant["from_seat"] == message["seat_id"] {
					workerTLS[grant["to_seat"]] = true
				} else {
					workerTLS[grant["from_seat"]] = true
				}
			}
		}
		checkUnique(c, at(path, "grants"), pairs, "pairs")

		_, tickets := message["lane_tickets"]
		_, peers := message["lane_peers"]
		if tickets && peers {
			c.fail(InvalidValue, at(path, "lane_peers"), "a seat gets lane_tickets (an agent seat) or lane_peers (a Worker seat), not both")
		}
		for _, field := range []string{"lane_tickets", "lane_peers"} {
			entries := list(message[field])
			named := make([]any, len(entries))
			for index, entry := range entries {
				named[index] = dict(entry)["seat_id"]
			}
			checkUnique(c, at(path, field), named, "seats")
			for index := range entries {
				if !workerTLS[named[index]] {
					c.fail(InvalidValue, at(atIndex(at(path, field), index), "seat_id"), "the other seat of a worker-tls grant of the message")
				}
			}
		}

		relays, present := message["relays"]
		if relayed != present {
			c.fail(InvalidValue, at(path, "relays"), "relays come exactly with a relay grant")
		}
		checkUnique(c, at(path, "relays"), pluck(relays, "agent_id"), "agents")
		checkUnique(c, at(path, "relays"), pluck(relays, "relay_id"), "relays")
	})

	streamReceiptRow = object(
		req("seat_id", runID),
		req("lane", runName),
		req("peer", runID),
		req("dir", enum(StreamDirOut, StreamDirIn)),
		req("frames", nonNegativeInt),
		req("bytes", nonNegativeInt),
		req("units", nonNegativeInt),
		req("lost", nonNegativeInt),
		req("chain_head", sha256Hex),
	)

	streamReceiptsPayload = payload([]field{
		req("seat_id", runID),
		opt("round", round),
		opt("period", object(req("started_at", periodStart), req("seconds", integer(ReceiptsPeriodSeconds, ReceiptsPeriodSeconds)))),
		req("lanes", array(streamReceiptRow, 1, MaxEntryItems)),
		req("batch", object(req("merkle_root", sha256Hex), req("artifact", artifactDigest))),
	})
)

func directoryURLProblem(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return "an absolute URL"
	}
	host := strings.ToLower(parsed.Hostname())
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	password, _ := parsed.User.Password()
	if !(parsed.Scheme == "https" || (parsed.Scheme == "http" && loopback)) || parsed.User.Username() != "" || password != "" ||
		parsed.Fragment != "" || strings.Contains(value, "#") || host == "" {
		return "an https URL (http only on a loopback host), without user info or fragment"
	}
	return ""
}

func sameNumber(left, right any) bool {
	a, leftOK := numberValue(left)
	b, rightOK := numberValue(right)
	return leftOK && rightOK && a == b
}

func streamReceiptsRules(c *checker, payloadPath string, body map[string]any, authorKind any, permitted bool) {
	_, round := body["round"]
	_, period := body["period"]
	if round == period {
		c.fail(InvalidValue, at(payloadPath, "round"), "receipts cover a round or a period, exactly one of them")
	}
	rows := list(body["lanes"])
	keys := make([]any, len(rows))
	seats := map[any]bool{}
	for index, raw := range rows {
		row := dict(raw)
		keys[index] = fmt.Sprintf("%v\n%v\n%v\n%v", row["seat_id"], row["lane"], row["peer"], row["dir"])
		seats[row["seat_id"]] = true
	}
	checkUnique(c, at(payloadPath, "lanes"), keys, "rows (seat, lane, peer, dir)")
	if !permitted {
		return
	}
	switch authorKind {
	case "member":
		for index, raw := range rows {
			if dict(raw)["seat_id"] != body["seat_id"] {
				c.fail(AuthorNotPermitted, at(atIndex(at(payloadPath, "lanes"), index), "seat_id"), "a member's rows are its own seat's")
			}
		}
	case "orchestrator":
		if len(rows) == 0 || dict(rows[0])["seat_id"] != body["seat_id"] {
			c.fail(AuthorNotPermitted, at(payloadPath, "lanes.0.seat_id"), "the first row is the author's seat")
		}
		if len(seats) > MaxBatchedReports {
			c.fail(InvalidValue, at(payloadPath, "lanes"), fmt.Sprintf("an orchestrator batches at most %d seats", MaxBatchedReports))
		}
	}
}

func slicesContainsAny(values []any, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

type SeatOfferStreams struct {
	EngineKey   OfferEngineKey            `json:"engine_key"`
	Lanes       map[string]StreamLane     `json:"lanes"`
	Groups      map[string]StreamGroup    `json:"groups,omitempty"`
	Collectives map[string]LaneCollective `json:"collectives,omitempty"`
	Limits      *StreamLimits             `json:"limits,omitempty"`
}

type OfferEngineKey struct {
	KeyID     string `json:"key_id"`
	PublicKey string `json:"public_key"`
}

type StreamLane struct {
	From               string              `json:"from"`
	To                 string              `json:"to"`
	Mode               string              `json:"mode"`
	Pair               PairRule            `json:"pair"`
	Choose             StreamChooser       `json:"choose"`
	FrameMaxBytes      uint32              `json:"frame_max_bytes"`
	WindowFrames       uint64              `json:"window_frames"`
	RateBytesPerSecond uint64              `json:"rate_bytes_per_second,omitempty"`
	Retain             *StreamRetain       `json:"retain,omitempty"`
	ResumeSeconds      int64               `json:"resume_seconds"`
	Class              string              `json:"class"`
	Relay              string              `json:"relay"`
	Receipts           StreamReceiptsEvery `json:"receipts"`
	Audit              *StreamAudit        `json:"audit,omitempty"`
	Locality           *StreamLocality     `json:"locality,omitempty"`
}

type StreamChooser struct {
	Kind   string `json:"kind"`
	Sticky *bool  `json:"sticky,omitempty"`
	Lane   string `json:"lane,omitempty"`
}

type StreamRetain struct {
	Frames   int    `json:"frames"`
	MaxBytes uint64 `json:"max_bytes"`
	Seconds  int64  `json:"seconds"`
	ByKey    bool   `json:"by_key"`
}

type StreamReceiptsEvery struct {
	EveryFrames  uint64 `json:"every_frames"`
	EverySeconds int64  `json:"every_seconds"`
}

type StreamAudit struct {
	SampleRate float64 `json:"sample_rate"`
}

type StreamLocality struct {
	Same string `json:"same"`
}

type StreamGroup struct {
	Role        string        `json:"role"`
	By          string        `json:"by,omitempty"`
	WholeChains bool          `json:"whole_chains"`
	Chains      *StreamChains `json:"chains,omitempty"`
}

type StreamChains struct {
	Min int64 `json:"min"`
	Max int64 `json:"max"`
}

type LaneCollective struct {
	Group    string `json:"group"`
	By       string `json:"by,omitempty"`
	Op       string `json:"op"`
	Combine  string `json:"combine,omitempty"`
	Medium   string `json:"medium"`
	MaxBytes int64  `json:"max_bytes"`
}

type StreamLimits struct {
	Lanes              int64 `json:"lanes"`
	Degree             int64 `json:"degree"`
	RetainBytesPerSeat int64 `json:"retain_bytes_per_seat"`
}

const (
	MaxStreamLanes            = 16
	MaxStreamDegree           = 16
	MaxLaneCollectives        = 16
	MaxStreamFrameBytes       = 16_777_216
	MaxStreamWindowFrames     = 64
	MaxStreamRetainPairBytes  = 268_435_456
	MaxStreamRetainFrames     = 65_536
	MaxStreamRetainSeconds    = 600
	MaxStreamResumeSeconds    = 60
	MaxStreamReceiptFrames    = 65_536
	MaxStreamReceiptSeconds   = 600
	MaxStreamRetainSeatBytes  = 2_147_483_648
	MaxLaneCollectiveBytes    = 8_589_934_592
	maxExternalMembers        = 10_000
	streamShardOffsetMaxUnits = MaxShardUnits
)

var (
	streamLocalityLabel = enum("orchestrator", "site", "region", "agent", "room")

	lanePairRule = refine(object(
		opt("all", literal(true)),
		opt("hash", object(req("fanout", integer(1, MaxStreamDegree)))),
		opt("reverse", runName),
		opt("shard", str(0, -1, `^(?:same|next|prev|first|last|\+[1-9][0-9]{0,3})$`)),
		opt("from_shard", enum("first", "last")),
		opt("within", runName),
	), func(c *checker, path string, value any) {
		pair := dict(value)
		rules := 0
		for _, name := range []string{"all", "hash", "reverse", "shard"} {
			if _, found := pair[name]; found {
				rules++
			}
		}
		if rules != 1 {
			c.fail(InvalidValue, path, "a pair rule has exactly one of all, hash, reverse and shard")
		}
		if shard, _ := pair["shard"].(string); len(shard) > 1 && shard[0] == '+' {
			offset := 0
			_, _ = fmt.Sscanf(shard[1:], "%d", &offset)
			if offset < 2 || offset >= streamShardOffsetMaxUnits {
				c.fail(InvalidValue, at(path, "shard"), fmt.Sprintf("+k is 2..%d: next says +1", streamShardOffsetMaxUnits-1))
			}
		}
		if _, reverse := pair["reverse"]; reverse {
			_, fromShard := pair["from_shard"]
			_, within := pair["within"]
			if fromShard || within {
				name := "within"
				if fromShard {
					name = "from_shard"
				}
				c.fail(InvalidValue, at(path, name), "reverse takes the pairs of its lane as they are")
			}
		}
	})

	streamChooser = union("kind", map[any]node{
		"fixed":        object(req("kind", literal("fixed"))),
		"hash":         object(req("kind", literal("hash"))),
		"least-loaded": object(req("kind", literal("least-loaded")), opt("sticky", boolean)),
		"weighted":     object(req("kind", literal("weighted")), opt("sticky", boolean)),
		"follow":       object(req("kind", literal("follow")), req("lane", runName)),
		"path":         object(req("kind", literal("path")), req("lane", runName)),
		"program":      object(req("kind", literal("program"))),
	})

	sampleRate = func(c *checker, path string, value any) status {
		number, ok := numberValue(value)
		if !ok {
			return typeError(c, path, value, "expected a number")
		}
		if !(number > 0 && number <= 1) {
			c.fail(InvalidValue, path, "a share in (0, 1]")
			return dirty
		}
		return valid
	}

	streamLane = object(
		req("from", runName),
		req("to", runName),
		req("mode", enum("frames", "bytes")),
		req("pair", lanePairRule),
		req("choose", streamChooser),
		req("frame_max_bytes", integer(1, MaxStreamFrameBytes)),
		req("window_frames", integer(1, MaxStreamWindowFrames)),
		opt("rate_bytes_per_second", integer(1, maxSafeInteger)),
		opt("retain", object(
			req("frames", integer(1, MaxStreamRetainFrames)),
			req("max_bytes", integer(1, MaxStreamRetainPairBytes)),
			req("seconds", integer(1, MaxStreamRetainSeconds)),
			req("by_key", boolean),
		)),
		req("resume_seconds", integer(0, MaxStreamResumeSeconds)),
		req("class", enum("latency", "bulk")),
		req("relay", enum("refused", "allowed")),
		req("receipts", object(
			req("every_frames", integer(1, MaxStreamReceiptFrames)),
			req("every_seconds", integer(1, MaxStreamReceiptSeconds)),
		)),
		opt("audit", object(req("sample_rate", sampleRate))),
		opt("locality", object(req("same", streamLocalityLabel))),
	)

	streamGroup = object(
		req("role", runName),
		opt("by", anyOf(streamLocalityLabel, literal("shard"))),
		req("whole_chains", boolean),
		opt("chains", object(req("min", integer(1, maxExternalMembers)), req("max", integer(1, maxExternalMembers)))),
	)

	laneCollective = object(
		req("group", runName),
		opt("by", literal("shard")),
		req("op", enum("broadcast", "gather", "allgather", "allreduce")),
		opt("combine", literal("program")),
		req("medium", literal("lane")),
		req("max_bytes", integer(1, MaxLaneCollectiveBytes)),
	)

	seatOfferStreams = refine(object(
		req("engine_key", object(req("key_id", runID), req("public_key", publicKey))),
		req("lanes", maxKeys(record(runName, streamLane), 0, MaxStreamLanes, "lanes")),
		opt("groups", maxKeys(record(runName, streamGroup), 0, MaxStreamGroups, "groups")),
		opt("collectives", maxKeys(record(runName, laneCollective), 0, MaxLaneCollectives, "collectives")),
		opt("limits", object(
			req("lanes", integer(1, MaxStreamLanes)),
			req("degree", integer(1, MaxStreamDegree)),
			req("retain_bytes_per_seat", integer(0, MaxStreamRetainSeatBytes)),
		)),
	), func(c *checker, path string, value any) {
		streams := dict(value)
		lanes := len(dict(streams["lanes"]))
		if lanes == 0 && len(dict(streams["collectives"])) == 0 {
			c.fail(InvalidValue, at(path, "lanes"), "a lane role's offer names a lane or a lane collective")
		}
		if _, limits := streams["limits"]; (lanes > 0) != limits {
			c.fail(InvalidValue, at(path, "limits"), "an offer's stream limits come with its lanes, and only then")
		}
	})
)
