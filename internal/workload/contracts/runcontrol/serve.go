package runcontrol

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	ServeProgramProtocol = "beam-predict-program/v2"

	ServeSessionsProtocol = "serve-sessions/v1"

	RunStreamsProtocol = "run-streams/v1"

	MaxServeModelFiles = 256

	MaxServeWallSeconds = 86_400
)

type ServedModelFile struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
}

type ServedModel struct {
	Source   string            `json:"source"`
	Endpoint string            `json:"endpoint,omitempty"`
	Repo     string            `json:"repo"`
	Revision string            `json:"revision"`
	Format   string            `json:"format"`
	Entry    *string           `json:"entry,omitempty"`
	Files    []ServedModelFile `json:"files"`
	Base     *ServedModel      `json:"base,omitempty"`
}

const (
	MaxSlotModels = 4

	MaxSlotModelFiles = 64

	ModelsMountDir = "/models"

	ModelsEnv = "BEAM_MODELS"
)

type BoundModel struct {
	Source       string            `json:"source"`
	Endpoint     string            `json:"endpoint,omitempty"`
	Repo         string            `json:"repo"`
	Revision     string            `json:"revision"`
	Format       string            `json:"format"`
	Entry        *string           `json:"entry,omitempty"`
	Files        []ServedModelFile `json:"files"`
	Confidential bool              `json:"confidential,omitempty"`
	HubAccess    string            `json:"hub_access,omitempty"`
}

const ModelHubAccessGrant = "grant"

func (m BoundModel) ReadsWithRunGrant() bool {
	return m.Source == "beam-hub" && m.HubAccess == ModelHubAccessGrant
}

type SeatOfferServe struct {
	Protocol      string          `json:"protocol"`
	Slot          string          `json:"slot"`
	Model         ServedModel     `json:"model"`
	Options       json.RawMessage `json:"options,omitempty"`
	PredictSHA256 string          `json:"predict_sha256"`
	HubAccess     string          `json:"hub_access,omitempty"`
}

const ServeHubAccessGrant = "grant"

type ServeTicket struct {
	TicketID  string `json:"ticket_id"`
	SHA256    string `json:"sha256"`
	ExpiresAt string `json:"expires_at"`
}

type SeatEndpoint struct {
	Protocol             string `json:"protocol"`
	BaseURL              string `json:"base_url"`
	TLSCertificateSHA256 string `json:"tls_certificate_sha256"`
	Host                 string `json:"host,omitempty"`
	ExpiresAt            string `json:"expires_at"`
}

type SeatRuntime struct {
	Header
	RunID     string       `json:"run_id"`
	SeatID    string       `json:"seat_id"`
	AttemptID string       `json:"attempt_id"`
	Runtime   SeatEndpoint `json:"runtime"`
}

type SeatRuntimeAck struct {
	AckHeader
	SeatID *string `json:"seat_id"`
}

var (
	huggingFaceRepo     = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	huggingFaceRevision = str(0, -1, `^[a-f0-9]{40}$`)
	serveFormatID       = str(0, -1, `^[a-z0-9][a-z0-9./+-]{0,63}$`)
	serveModelPath      = str(1, 512, "", serveModelPathRule)

	servedModelFile = object(
		req("path", serveModelPath),
		req("size_bytes", integer(0, maxSafeInteger)),
		opt("sha256", sha256Hex),
	)

	beamHubModelFile = object(
		req("path", serveModelPath),
		req("size_bytes", integer(0, maxSafeInteger)),
		req("sha256", sha256Hex),
	)

	servedBaseModel = union("source", map[any]node{
		"huggingface": refine(object(servedModelFields()...), checkServedModel),
		"beam-hub":    refine(object(beamHubModelFields()...), checkServedModel),
	})
	servedModel = union("source", map[any]node{
		"huggingface": refine(object(append(servedModelFields(), opt("base", servedBaseModel))...), checkServedModel),
		"beam-hub":    refine(refine(object(append(beamHubModelFields(), opt("base", servedBaseModel))...), checkServedModel), checkSameHubBase),
	})

	seatOfferServe = object(
		req("protocol", literal(ServeProgramProtocol)),
		req("slot", runName),
		req("model", servedModel),
		opt("options", inlineJSON),
		req("predict_sha256", sha256Hex),
		opt("hub_access", literal(ServeHubAccessGrant)),
	)

	serveTicket = object(req("ticket_id", runID), req("sha256", sha256Hex), req("expires_at", timestamp))

	serveRuntime = object(
		req("protocol", literal(ServeSessionsProtocol)),
		req("base_url", str(0, 2_048, "", cleanHTTPSURL)),
		req("tls_certificate_sha256", sha256Hex),
		req("expires_at", timestamp),
	)

	runStreamsRuntime = object(
		req("protocol", literal(RunStreamsProtocol)),
		req("base_url", str(0, 2_048, "", cleanHTTPSURL)),
		req("tls_certificate_sha256", sha256Hex),
		req("host", str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_.:-]{0,159}$`)),
		req("expires_at", timestamp),
	)

	seatRuntimeSchema = object(fields(orchBase("seat_runtime"), []field{
		req("run_id", runID), req("seat_id", runID), req("attempt_id", runID),
		req("runtime", union("protocol", map[any]node{ServeSessionsProtocol: serveRuntime, RunStreamsProtocol: runStreamsRuntime})),
	})...)

	boundModel = refine(union("source", map[any]node{
		"huggingface": object(
			req("source", literal("huggingface")),
			req("repo", huggingFaceRepo), req("revision", huggingFaceRevision), req("format", serveFormatID),
			opt("entry", serveModelPath), req("files", array(beamHubModelFile, 1, MaxSlotModelFiles)),
			opt("confidential", literal(true)),
		),
		"beam-hub": object(
			req("source", literal("beam-hub")),
			req("endpoint", str(0, 2_048, "", beamHubEndpointRule)),
			req("repo", huggingFaceRepo), req("revision", huggingFaceRevision), req("format", serveFormatID),
			opt("entry", serveModelPath), req("files", array(beamHubModelFile, 1, MaxSlotModelFiles)),
			opt("confidential", literal(true)),
			opt("hub_access", literal(ModelHubAccessGrant)),
			opt("hub_authorization", str(0, -1, `^hsa_[a-z2-7]{24}$`)),
		),
	}), func(c *checker, path string, value any) {
		checkServedModel(c, path, value)
		model := dict(value)
		if model["source"] == "huggingface" && model["confidential"] == true {
			c.fail(InvalidValue, at(path, "confidential"), "an organization model is a Beam Hub model: a Hugging Face model is public")
		}
		if model["source"] == "beam-hub" && model["hub_access"] == ModelHubAccessGrant && model["confidential"] == true {
			c.fail(InvalidValue, at(path, "hub_access"), "an organization model runs on its organization's agents: it is never read with a run grant")
		}
		if _, named := model["hub_authorization"]; named && model["source"] == "beam-hub" && model["hub_access"] != ModelHubAccessGrant {
			c.fail(InvalidValue, at(path, "hub_authorization"), "an authorization comes with hub_access grant")
		}
	})

	slotModels = refine(record(str(0, -1, `^[a-z][a-zA-Z0-9_]{0,63}$`), boundModel), func(c *checker, path string, value any) {
		models := dict(value)
		if len(models) < 1 || len(models) > MaxSlotModels {
			c.fail(InvalidValue, path, fmt.Sprintf("1 to %d bound models", MaxSlotModels))
		}
		files := 0
		for _, model := range models {
			files += len(list(dict(model)["files"]))
		}
		if files > MaxSlotModelFiles {
			c.fail(LimitsExceeded, path, fmt.Sprintf("a slot's bound models hold at most %d files together", MaxSlotModelFiles))
		}
	})

	seatRuntimeAckSchema = acked(fields(ackFields("seat_runtime_ack", RunOrchSchemaVersion, runAckError),
		[]field{req("seat_id", nullable(runID))}))
)

func servedModelFields() []field {
	return []field{
		req("source", literal("huggingface")),
		req("repo", huggingFaceRepo),
		req("revision", huggingFaceRevision),
		req("format", serveFormatID),
		opt("entry", serveModelPath),
		req("files", array(servedModelFile, 1, MaxServeModelFiles)),
	}
}

func beamHubModelFields() []field {
	return []field{
		req("source", literal("beam-hub")),
		req("endpoint", str(0, 2_048, "", beamHubEndpointRule)),
		req("repo", huggingFaceRepo),
		req("revision", huggingFaceRevision),
		req("format", serveFormatID),
		opt("entry", serveModelPath),
		req("files", array(beamHubModelFile, 1, MaxServeModelFiles)),
	}
}

func beamHubEndpointRule(value string) string {
	const message = "an https origin as serialized: lowercase, without default port, credentials, path or trailing slash"
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Opaque != "" || parsed.Host == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		"https://"+parsed.Host != value || strings.HasSuffix(parsed.Host, ":") ||
		!canonicalHubHost(parsed.Hostname(), strings.HasPrefix(parsed.Host, "[")) {
		return message
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 || number == 443 || strconv.Itoa(number) != port {
			return message
		}
	}
	return ""
}

var (
	hubHostPattern         = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	hubNumericLabelPattern = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)$`)
	hubIPv4Pattern         = regexp.MustCompile(`^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$`)
)

func canonicalHubHost(host string, bracketed bool) bool {
	if bracketed {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == "" && whatwgIPv6(ip) == host
	}
	if !hubHostPattern.MatchString(host) {
		return false
	}
	return !hubNumericLabelPattern.MatchString(host[strings.LastIndexByte(host, '.')+1:]) || hubIPv4Pattern.MatchString(host)
}

func whatwgIPv6(ip netip.Addr) string {
	raw := ip.As16()
	var pieces [8]uint16
	for i := range pieces {
		pieces[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	start, length := -1, 1
	for i := 0; i < 8; {
		if pieces[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && pieces[j] == 0 {
			j++
		}
		if j-i > length {
			start, length = i, j-i
		}
		i = j
	}
	var out strings.Builder
	for i := 0; i < 8; i++ {
		if start >= 0 && i >= start && i < start+length {
			if i == 0 {
				out.WriteString("::")
			} else if i == start {
				out.WriteByte(':')
			}
			continue
		}
		out.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
		if i != 7 {
			out.WriteByte(':')
		}
	}
	return out.String()
}

var serveModelPathBad = regexp.MustCompile(`[\x00-\x1f\x7f\\]`)

func serveModelPathRule(path string) string {
	bad := strings.HasPrefix(path, "/") || serveModelPathBad.MatchString(path)
	for _, part := range strings.Split(path, "/") {
		bad = bad || part == "" || part == "." || part == ".."
	}
	if bad {
		return "a relative path without empty, . or .. parts, backslashes or control characters"
	}
	return ""
}

func checkServedModel(c *checker, path string, value any) {
	model := dict(value)
	paths := pluck(model["files"], "path")
	checkUnique(c, at(path, "files"), paths, "model file paths")
	if entry, ok := model["entry"].(string); ok {
		found := false
		for _, candidate := range paths {
			found = found || candidate == entry
		}
		if !found {
			c.fail(InvalidValue, at(path, "entry"), "entry is one of files")
		}
	}
}

func checkSameHubBase(c *checker, path string, value any) {
	model := dict(value)
	base := dict(model["base"])
	if base["source"] == "beam-hub" && base["endpoint"] != model["endpoint"] {
		c.fail(InvalidValue, at(at(path, "base"), "endpoint"), "a Beam Hub base is on the adapter's Hub")
	}
}

func cleanHTTPSURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() {
		return "an absolute URL"
	}
	if parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		strings.ContainsAny(value, "?#") || parsed.Hostname() == "" {
		return "a clean https URL: no user info, query or fragment"
	}
	return ""
}

func checkSeatOfferServe(c *checker, path string, offer map[string]any) {
	serve, serving := offer["serve"].(map[string]any)
	seats := list(offer["seats"])
	if serving {
		if offer["lifetime"] != "session" {
			c.fail(LifetimeMismatch, at(path, "lifetime"), "a serve seat is a session seat")
		}
		slots := list(offer["slots"])
		if len(slots) != 1 || dict(slots[0])["slot"] != serve["slot"] {
			c.fail(InvalidValue, at(at(path, "serve"), "slot"), "a serve offer's one slot is its serve slot")
		}
		checkServeSlices(c, path, offer, seats)
	}
	checkServeHead(c, path, offer, seats, serving)
	for index, seat := range seats {
		_, ticket := dict(seat)["serve_ticket"]
		if ticket != serving {
			c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "serve_ticket"),
				"a serve offer's seats carry their ticket, and only a serve offer's")
		}
	}
}

func checkServeSlices(c *checker, path string, offer map[string]any, seats []any) {
	if _, lanes := offer["streams"]; !lanes {
		if len(seats) != 1 {
			c.fail(InvalidValue, at(path, "seats"), "a serve offer places one seat, or the slices of a serve role with lanes (streams)")
		}
		return
	}
	seen := map[float64]bool{}
	sharded := false
	for index, seat := range seats {
		shard, named := dict(seat)["shard"]
		if !named {
			continue
		}
		sharded = true
		number, ok := shardNumber(dict(shard)["shard"])
		if !ok {
			continue
		}
		if seen[number] {
			c.fail(InvalidValue, at(atIndex(at(path, "seats"), index), "shard"), "a serve offer's slices are distinct shards of the run's one chain")
		}
		seen[number] = true
	}
	if !sharded {
		c.fail(InvalidValue, at(atIndex(at(path, "seats"), 0), "shard"), "a serve offer with lanes places slices: each seat carries its shard")
	}
}

func checkServeHead(c *checker, path string, offer map[string]any, seats []any, serving bool) {
	_, lanes := offer["streams"]
	heads, first := []int{}, -1
	for index, seat := range seats {
		entry := dict(seat)
		if shard, named := entry["shard"]; named && first == -1 {
			if number, ok := shardNumber(dict(shard)["shard"]); ok && number == 0 {
				first = index
			}
		}
		seatPath := atIndex(at(path, "seats"), index)
		head := entry["head"] == true
		if head {
			heads = append(heads, index)
			if _, named := entry["shard"]; named {
				c.fail(InvalidValue, at(seatPath, "shard"), "a head seat holds no shard")
			}
		}
		if _, named := entry["resources"]; named != head {
			c.fail(InvalidValue, at(seatPath, "resources"), "a head seat carries its role's resources, and only a head seat")
		}
	}
	switch {
	case len(heads) == 0:
	case !serving || !lanes:
		c.fail(InvalidValue, at(atIndex(at(path, "seats"), heads[0]), "head"), "a head seat is a split serve's: its offer serves, with streams")
	case len(heads) > 1:
		c.fail(InvalidValue, at(atIndex(at(path, "seats"), heads[1]), "head"), "an offer places at most one head seat")
	case first == -1 || heads[0] != first+1:
		c.fail(InvalidValue, at(atIndex(at(path, "seats"), heads[0]), "head"), "a head seat follows shard 0's seat in its offer")
	}
}

func shardNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case float64:
		return typed, true
	}
	return 0, false
}
