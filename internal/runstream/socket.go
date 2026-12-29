package runstream

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	SocketProtocol = "seat-socket/v1"

	SocketFeature = "seat-socket"

	SocketPath = ".beam/seat.sock"

	SocketMaxHeaderBytes = 65_536

	SocketMaxPayloadBytes = MaxFrameBytes

	SocketMaxCauses = 255

	SocketMaxCombineChunks = 64

	SocketMaxSeatGroups = 16

	SocketMaxReadFrames = 65_536
)

const (
	SocketFromProgram = "program"
	SocketFromHost    = "host"
)

const (
	SocketSendType        = "send"
	SocketReadType        = "read"
	SocketRouteType       = "route"
	SocketBindType        = "bind"
	SocketReplayType      = "replay"
	SocketReleaseType     = "release"
	SocketCollectiveType  = "collective"
	SocketConnectType     = "connect"
	SocketCombineDoneType = "combine.done"
	SocketExportDoneType  = "export.done"
	SocketImportDoneType  = "import.done"
	SocketAuditDoneType   = "audit.done"
)

const (
	SocketDirectoryType        = "directory"
	SocketFrameType            = "frame"
	SocketSentType             = "sent"
	SocketBlockedType          = "blocked"
	SocketReadyType            = "ready"
	SocketLostType             = "lost"
	SocketRoutedType           = "routed"
	SocketConnectedType        = "connected"
	SocketAcceptedType         = "accepted"
	SocketCollectiveDoneType   = "collective.done"
	SocketCollectiveFailedType = "collective.failed"
	SocketSeatJoinedType       = "seat.joined"
	SocketSeatLostType         = "seat.lost"
	SocketRouteMovedType       = "route.moved"
	SocketCombineRequestType   = "combine.request"
	SocketExportRequestType    = "export.request"
	SocketImportRequestType    = "import.request"
	SocketAuditRequestType     = "audit.request"
)

var (
	SocketProgramTypes = []string{SocketSendType, SocketReadType, SocketRouteType, SocketBindType, SocketReplayType, SocketReleaseType,
		SocketCollectiveType, SocketConnectType, SocketCombineDoneType, SocketExportDoneType, SocketImportDoneType, SocketAuditDoneType}
	SocketHostTypes = []string{SocketDirectoryType, SocketFrameType, SocketSentType, SocketBlockedType, SocketReadyType, SocketLostType,
		SocketRoutedType, SocketConnectedType, SocketAcceptedType, SocketCollectiveDoneType, SocketCollectiveFailedType,
		SocketSeatJoinedType, SocketSeatLostType, SocketRouteMovedType, SocketCombineRequestType, SocketExportRequestType, SocketImportRequestType,
		SocketAuditRequestType}

	SocketPayloadTypes = []string{SocketSendType, SocketFrameType}

	SocketDescriptorTypes = []string{SocketConnectedType, SocketAcceptedType}
)

const (
	DirOut = "out"
	DirIn  = "in"
)

const (
	RouteMovedPeerLost         = "peer_lost"
	RouteMovedDirectoryChanged = "directory_changed"
)

const (
	CollectiveFailedPeerLost     = "peer_lost"
	CollectiveFailedEpochFenced  = "epoch_fenced"
	CollectiveFailedMismatch     = "mismatch"
	CollectiveFailedNotSupported = "not_supported"
)

type SocketCause struct {
	Lane string `json:"lane"`
	Seq  uint64 `json:"seq"`
}

type SocketSend struct {
	Type   string        `json:"type"`
	Lane   string        `json:"lane"`
	Key    string        `json:"key"`
	To     *string       `json:"to,omitempty"`
	Cause  []SocketCause `json:"cause,omitempty"`
	Commit *string       `json:"commit,omitempty"`
	Units  *uint32       `json:"units,omitempty"`
}

type SocketRead struct {
	Type   string `json:"type"`
	Frames int    `json:"frames"`
}

type SocketRoute struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	Key  string `json:"key"`
}

type SocketBind struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	Key  string `json:"key"`
	To   string `json:"to"`
}

type SocketReplay struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	Key  string `json:"key"`
	To   string `json:"to"`
}

type SocketRelease struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	Key  string `json:"key"`
}

type SocketCollective struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Tag  string `json:"tag"`
	Path string `json:"path"`
}

type SocketConnect struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	To   string `json:"to"`
}

type SocketCombineDone struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Tag  string `json:"tag"`
	Path string `json:"path"`
}

type SocketExportDone struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Path      string `json:"path"`
}

type SocketImportDone struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
}

type SocketAuditDone struct {
	Type    string `json:"type"`
	Audit   string `json:"audit"`
	Verdict string `json:"verdict"`
	Path    string `json:"path"`
}

type SocketDirectory struct {
	Type  string `json:"type"`
	Epoch uint64 `json:"epoch"`
	Path  string `json:"path"`
}

type SocketFrame struct {
	Type   string        `json:"type"`
	Lane   string        `json:"lane"`
	From   string        `json:"from"`
	Seq    uint64        `json:"seq"`
	Key    string        `json:"key"`
	Cause  []SocketCause `json:"cause"`
	Commit *string       `json:"commit"`
	Units  uint32        `json:"units"`
}

type SocketSent struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	Seq  uint64 `json:"seq"`
	To   string `json:"to"`
}

type SocketBlocked struct {
	Type string  `json:"type"`
	Lane string  `json:"lane"`
	To   *string `json:"to"`
}

type SocketReady struct {
	Type string  `json:"type"`
	Lane string  `json:"lane"`
	To   *string `json:"to"`
}

type SocketLost struct {
	Type   string    `json:"type"`
	Lane   string    `json:"lane"`
	Peer   string    `json:"peer"`
	Dir    string    `json:"dir"`
	Seq    [2]uint64 `json:"seq"`
	Reason string    `json:"reason"`
}

type SocketRouted struct {
	Type string  `json:"type"`
	Lane string  `json:"lane"`
	Key  string  `json:"key"`
	To   *string `json:"to"`
}

type SocketConnected struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	To   string `json:"to"`
	Key  string `json:"key"`
}

type SocketAccepted struct {
	Type string `json:"type"`
	Lane string `json:"lane"`
	From string `json:"from"`
	Key  string `json:"key"`
}

type SocketCollectiveDone struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Tag  string `json:"tag"`
	Path string `json:"path"`
}

type SocketCollectiveFailed struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Tag    string `json:"tag"`
	Reason string `json:"reason"`
}

type SocketMembership struct {
	Type   string            `json:"type"`
	Seat   string            `json:"seat"`
	Role   string            `json:"role"`
	Shard  *int              `json:"shard"`
	Range  *[2]int           `json:"range"`
	Groups map[string]string `json:"groups"`
	Epoch  uint64            `json:"epoch"`
}

type SocketRouteMoved struct {
	Type   string  `json:"type"`
	Lane   string  `json:"lane"`
	Key    string  `json:"key"`
	From   string  `json:"from"`
	To     *string `json:"to"`
	Reason string  `json:"reason"`
}

type SocketCombineRequest struct {
	Type   string   `json:"type"`
	Name   string   `json:"name"`
	Tag    string   `json:"tag"`
	Chunks []string `json:"chunks"`
}

type SocketExportRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	ForSeat   string `json:"for_seat"`
}

type SocketImportRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Path      string `json:"path"`
}

type SocketAuditRequest struct {
	Type   string       `json:"type"`
	Audit  string       `json:"audit"`
	Lane   string       `json:"lane"`
	From   string       `json:"from"`
	To     string       `json:"to"`
	Round  *uint64      `json:"round"`
	Frames []AuditFrame `json:"frames"`
	Path   string       `json:"path"`
}

var (
	routingKeyPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,19})$`)
	pathSegment       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	tagPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	instancePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

func boundedStr(pattern string, minLength, maxLength int) schema {
	re := regexp.MustCompile(pattern)
	return func(c *checker, path string, n node) status {
		text, ok := n.value.(string)
		if !n.present || !ok {
			return c.typeIssue(path, n, "string")
		}
		result := valid
		length := utf16Length(text)
		if maxLength >= 0 && length > maxLength {
			c.add(CodeInvalidValue, path, fmt.Sprintf("at most %d characters", maxLength))
			result = dirty
		}
		if !re.MatchString(text) {
			c.add(CodeInvalidValue, path, "does not match "+pattern)
			result = dirty
		}
		if minLength >= 0 && length < minLength {
			c.add(CodeInvalidValue, path, fmt.Sprintf("at least %d characters", minLength))
			result = dirty
		}
		return result
	}
}

func ValidWorkspacePath(value string) bool {
	return utf16Length(value) <= 512 && plainSegments(value) && notReserved(value)
}

func plainSegments(value string) bool {
	for segment := range strings.SplitSeq(value, "/") {
		if !pathSegment.MatchString(segment) {
			return false
		}
	}
	return true
}

func notReserved(value string) bool {
	first, _, _ := strings.Cut(value, "/")
	return first != "rpc" && first != "inbox"
}

var (
	socketLane     = laneSchema
	socketSeat     = idField
	socketSeq      = integer(1, MaxSeq)
	socketEpoch    = integer(1, MaxSeq)
	socketUnits    = integer(0, 1<<32-1)
	socketRoleName = laneSchema
	socketKey      = refined(str(`^(0|[1-9][0-9]{0,19})$`, -1), func(key string) bool {
		return !routingKeyPattern.MatchString(key) || len(key) < 20 || key <= "18446744073709551615"
	}, "a routing key is at most 2^64 - 1")
	socketCommit = boundedStr(`^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`, 4, (MaxCommitBytes+2)/3*4)
	socketCauses = array(object([]field{{"lane", laneSchema}, {"seq", socketSeq}}), SocketMaxCauses)
	socketTag    = str(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`, -1)
	socketPath   = refined(refined(str(`(?s)^.*$`, 512), plainSegments, "workspace path must be relative with plain segments"),
		notReserved, "rpc/ and inbox/ are reserved for the Worker host")
	socketRequestID = idField
	socketDir       = enum(DirOut, DirIn)
	socketPeer      = nullable(socketSeat)
)

func tuple2(first, second schema) schema {
	return func(c *checker, path string, n node) status {
		items, ok := n.value.([]any)
		if !n.present || !ok {
			return c.typeIssue(path, n, "array")
		}
		if len(items) != 2 {
			c.add(CodeInvalidValue, path, "exactly 2 items")
			if len(items) < 2 {
				return aborted
			}
		}
		result := first(c, joinPath(path, "0"), node{items[0], true})
		return max2(result, second(c, joinPath(path, "1"), node{items[1], true}))
	}
}

func arrayBounds(item schema, lo, hi int) schema {
	inner := array(item, hi)
	return func(c *checker, path string, n node) status {
		result := inner(c, path, n)
		if items, ok := n.value.([]any); ok && len(items) < lo {
			c.add(CodeInvalidValue, path, fmt.Sprintf("at least %d items", lo))
			result = max2(result, dirty)
		}
		return result
	}
}

func stringRecord(key, value schema) schema {
	return func(c *checker, path string, n node) status {
		object, ok := n.value.(map[string]any)
		if !n.present || !ok {
			return c.typeIssue(path, n, "object")
		}
		keys := make([]string, 0, len(object))
		for name := range object {
			keys = append(keys, name)
		}
		slices.Sort(keys)
		result := valid
		for _, name := range keys {
			at := joinPath(path, name)
			result = max2(result, key(c, at, node{name, true}))
			result = max2(result, value(c, at, node{object[name], true}))
		}
		return result
	}
}

func message(messageType string, fields ...field) schema {
	return object(append([]field{{"type", literal(messageType)}}, fields...), socketRules)
}

var membershipFields = []field{
	{"seat", socketSeat},
	{"role", socketRoleName},
	{"shard", nullable(integer(0, MaxSeq))},
	{"range", nullable(tuple2(integer(0, MaxSeq), integer(1, MaxSeq)))},
	{"groups", stringRecord(laneSchema, str(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`, -1))},
	{"epoch", socketEpoch},
}

var socketProgramSchemas = map[string]schema{
	SocketSendType: message(SocketSendType, field{"lane", socketLane}, field{"key", socketKey}, field{"to", optional(socketSeat)},
		field{"cause", optional(socketCauses)}, field{"commit", optional(socketCommit)}, field{"units", optional(socketUnits)}),
	SocketReadType:        message(SocketReadType, field{"frames", integer(1, SocketMaxReadFrames)}),
	SocketRouteType:       message(SocketRouteType, field{"lane", socketLane}, field{"key", socketKey}),
	SocketBindType:        message(SocketBindType, field{"lane", socketLane}, field{"key", socketKey}, field{"to", socketSeat}),
	SocketReplayType:      message(SocketReplayType, field{"lane", socketLane}, field{"key", socketKey}, field{"to", socketSeat}),
	SocketReleaseType:     message(SocketReleaseType, field{"lane", socketLane}, field{"key", socketKey}),
	SocketCollectiveType:  message(SocketCollectiveType, field{"name", socketLane}, field{"tag", socketTag}, field{"path", socketPath}),
	SocketConnectType:     message(SocketConnectType, field{"lane", socketLane}, field{"to", socketSeat}),
	SocketCombineDoneType: message(SocketCombineDoneType, field{"name", socketLane}, field{"tag", socketTag}, field{"path", socketPath}),
	SocketExportDoneType:  message(SocketExportDoneType, field{"request_id", socketRequestID}, field{"path", socketPath}),
	SocketImportDoneType:  message(SocketImportDoneType, field{"request_id", socketRequestID}),
	SocketAuditDoneType:   message(SocketAuditDoneType, field{"audit", socketRequestID}, field{"verdict", enum("pass", "fail")}, field{"path", socketPath}),
}

var socketHostSchemas = map[string]schema{
	SocketDirectoryType: message(SocketDirectoryType, field{"epoch", socketEpoch}, field{"path", socketPath}),
	SocketFrameType: message(SocketFrameType, field{"lane", socketLane}, field{"from", socketSeat}, field{"seq", socketSeq},
		field{"key", socketKey}, field{"cause", socketCauses}, field{"commit", nullable(socketCommit)}, field{"units", socketUnits}),
	SocketSentType:    message(SocketSentType, field{"lane", socketLane}, field{"seq", socketSeq}, field{"to", socketSeat}),
	SocketBlockedType: message(SocketBlockedType, field{"lane", socketLane}, field{"to", socketPeer}),
	SocketReadyType:   message(SocketReadyType, field{"lane", socketLane}, field{"to", socketPeer}),
	SocketLostType: message(SocketLostType, field{"lane", socketLane}, field{"peer", socketSeat}, field{"dir", socketDir},
		field{"seq", tuple2(socketSeq, socketSeq)}, field{"reason", enum(LostReasons...)}),
	SocketRoutedType:         message(SocketRoutedType, field{"lane", socketLane}, field{"key", socketKey}, field{"to", socketPeer}),
	SocketConnectedType:      message(SocketConnectedType, field{"lane", socketLane}, field{"to", socketSeat}, field{"key", socketKey}),
	SocketAcceptedType:       message(SocketAcceptedType, field{"lane", socketLane}, field{"from", socketSeat}, field{"key", socketKey}),
	SocketCollectiveDoneType: message(SocketCollectiveDoneType, field{"name", socketLane}, field{"tag", socketTag}, field{"path", socketPath}),
	SocketCollectiveFailedType: message(SocketCollectiveFailedType, field{"name", socketLane}, field{"tag", socketTag},
		field{"reason", enum(CollectiveFailedPeerLost, CollectiveFailedEpochFenced, CollectiveFailedMismatch, CollectiveFailedNotSupported)}),
	SocketSeatJoinedType: message(SocketSeatJoinedType, membershipFields...),
	SocketSeatLostType:   message(SocketSeatLostType, membershipFields...),
	SocketRouteMovedType: message(SocketRouteMovedType, field{"lane", socketLane}, field{"key", socketKey}, field{"from", socketSeat},
		field{"to", socketPeer}, field{"reason", enum(RouteMovedPeerLost, RouteMovedDirectoryChanged)}),
	SocketCombineRequestType: message(SocketCombineRequestType, field{"name", socketLane}, field{"tag", socketTag},
		field{"chunks", arrayBounds(socketPath, 1, SocketMaxCombineChunks)}),
	SocketExportRequestType: message(SocketExportRequestType, field{"request_id", socketRequestID}, field{"for_seat", socketSeat}),
	SocketImportRequestType: message(SocketImportRequestType, field{"request_id", socketRequestID}, field{"path", socketPath}),
	SocketAuditRequestType: message(SocketAuditRequestType, field{"audit", socketRequestID}, field{"lane", socketLane}, field{"from", socketSeat},
		field{"to", socketSeat}, field{"round", nullable(integer(1, MaxSeq))}, field{"frames", socketAuditFrames}, field{"path", socketPath}),
}

var socketAuditFrames = array(object([]field{
	{"position", integer(0, MaxSeq)},
	{"stream_id", str(`^[a-f0-9]{32}$`, -1)},
	{"seq", socketSeq},
}), MaxAuditFrames)

func socketRules(c *checker, path string, value map[string]any) {
	if causes, ok := value["cause"].([]any); ok {
		seen := map[string]bool{}
		for _, item := range causes {
			cause, _ := item.(map[string]any)
			lane, _ := cause["lane"].(string)
			seq, _ := cause["seq"].(json.Number)
			key := lane + "\n" + string(seq)
			if seen[key] {
				c.add(CodeInvalidValue, joinPath(path, "cause"), "causes must be unique")
				break
			}
			seen[key] = true
		}
	}
	switch value["type"] {
	case SocketLostType:
		seq, _ := value["seq"].([]any)
		if len(seq) == 2 {
			first, _ := number(node{seq[0], true})
			last, _ := number(node{seq[1], true})
			if first > last {
				c.add(CodeInvalidValue, joinPath(path, "seq.1"), "the last sequence number is at least the first")
			}
		}
	case SocketSeatJoinedType, SocketSeatLostType:
		ranged, _ := value["range"].([]any)
		if (value["shard"] == nil) != (value["range"] == nil) {
			c.add(CodeInvalidValue, joinPath(path, "range"), "a sharded seat names its shard and range, an unsharded one neither")
		}
		if len(ranged) == 2 {
			a, _ := number(node{ranged[0], true})
			b, _ := number(node{ranged[1], true})
			if a >= b {
				c.add(CodeInvalidValue, joinPath(path, "range.1"), "a range [a, b) has a < b")
			}
		}
		if groups, ok := value["groups"].(map[string]any); ok && len(groups) > SocketMaxSeatGroups {
			c.add(CodeInvalidValue, joinPath(path, "groups"), fmt.Sprintf("at most %d groups", SocketMaxSeatGroups))
		}
	case SocketAuditRequestType:
		frames, _ := value["frames"].([]any)
		seen := map[string]bool{}
		unique := true
		for index, item := range frames {
			frame, _ := item.(map[string]any)
			position, _ := number(node{frame["position"], true})
			if index > 0 {
				previous, _ := frames[index-1].(map[string]any)
				before, _ := number(node{previous["position"], true})
				if before >= position {
					c.add(CodeInvalidValue, joinPath(path, fmt.Sprintf("frames.%d.position", index)), "frames by position ascending, each once")
				}
			}
			streamID, _ := frame["stream_id"].(string)
			seq, _ := frame["seq"].(json.Number)
			key := streamID + "\n" + string(seq)
			if seen[key] {
				unique = false
			}
			seen[key] = true
		}
		if !unique {
			c.add(CodeInvalidValue, joinPath(path, "frames"), "frames (stream, sequence number) must be unique")
		}
		if len(frames) == 0 {
			c.add(CodeInvalidValue, joinPath(path, "frames"), "an audit has frames: without them the host appends unavailable itself")
		}
	case SocketCombineRequestType:
		chunks, _ := value["chunks"].([]any)
		seen := map[any]bool{}
		for _, chunk := range chunks {
			if seen[chunk] {
				c.add(CodeInvalidValue, joinPath(path, "chunks"), "chunks must be unique")
				break
			}
			seen[chunk] = true
		}
	}
}

func socketSchema(direction, messageType string) schema {
	switch direction {
	case SocketFromProgram:
		return socketProgramSchemas[messageType]
	case SocketFromHost:
		return socketHostSchemas[messageType]
	}
	return nil
}

func socketTarget(messageType string) any {
	switch messageType {
	case SocketSendType:
		return &SocketSend{}
	case SocketReadType:
		return &SocketRead{}
	case SocketRouteType:
		return &SocketRoute{}
	case SocketBindType:
		return &SocketBind{}
	case SocketReplayType:
		return &SocketReplay{}
	case SocketReleaseType:
		return &SocketRelease{}
	case SocketCollectiveType:
		return &SocketCollective{}
	case SocketConnectType:
		return &SocketConnect{}
	case SocketCombineDoneType:
		return &SocketCombineDone{}
	case SocketExportDoneType:
		return &SocketExportDone{}
	case SocketImportDoneType:
		return &SocketImportDone{}
	case SocketAuditDoneType:
		return &SocketAuditDone{}
	case SocketDirectoryType:
		return &SocketDirectory{}
	case SocketFrameType:
		return &SocketFrame{}
	case SocketSentType:
		return &SocketSent{}
	case SocketBlockedType:
		return &SocketBlocked{}
	case SocketReadyType:
		return &SocketReady{}
	case SocketLostType:
		return &SocketLost{}
	case SocketRoutedType:
		return &SocketRouted{}
	case SocketConnectedType:
		return &SocketConnected{}
	case SocketAcceptedType:
		return &SocketAccepted{}
	case SocketCollectiveDoneType:
		return &SocketCollectiveDone{}
	case SocketCollectiveFailedType:
		return &SocketCollectiveFailed{}
	case SocketSeatJoinedType, SocketSeatLostType:
		return &SocketMembership{}
	case SocketRouteMovedType:
		return &SocketRouteMoved{}
	case SocketCombineRequestType:
		return &SocketCombineRequest{}
	case SocketExportRequestType:
		return &SocketExportRequest{}
	case SocketImportRequestType:
		return &SocketImportRequest{}
	case SocketAuditRequestType:
		return &SocketAuditRequest{}
	}
	return nil
}

func ValidateSocketMessage(direction, messageType string, data []byte) (any, Issues) {
	if _, issues := validateSocketValue(direction, messageType, data); len(issues) > 0 {
		return nil, issues
	}
	target := socketTarget(messageType)
	if err := json.Unmarshal(data, target); err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: err.Error()}}
	}
	return target, nil
}

func validateSocketValue(direction, messageType string, data []byte) (map[string]any, Issues) {
	s := socketSchema(direction, messageType)
	if s == nil {
		return nil, Issues{{Code: CodeTypeMismatch, Path: "type", Message: fmt.Sprintf("%s is not a %s message", messageType, direction)}}
	}
	value, err := parseJSON(data)
	if err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: "not JSON: " + err.Error()}}
	}
	if object, ok := value.(map[string]any); ok {
		if kind, ok := object["type"].(string); ok && kind != messageType {
			return nil, Issues{{Code: CodeTypeMismatch, Path: "type", Message: fmt.Sprintf("payload type %s does not match %s", kind, messageType)}}
		}
	}
	if depth(value) > maxDepth {
		return nil, Issues{{Code: CodeInvalidValue, Message: fmt.Sprintf("nesting deeper than %d levels", maxDepth)}}
	}
	c := &checker{}
	s(c, "", node{value, true})
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	object, _ := value.(map[string]any)
	return object, nil
}

func SplitSocketRecord(data []byte) (header, payload []byte, issue *Issue) {
	refuse := func(path, message string) ([]byte, []byte, *Issue) {
		return nil, nil, &Issue{Code: CodeInvalidValue, Path: path, Message: message}
	}
	if len(data) < 4 {
		return refuse("header_len", "a record starts with a u32 header length")
	}
	headerLength := uint64(binary.BigEndian.Uint32(data))
	if headerLength < 2 || headerLength > SocketMaxHeaderBytes {
		return refuse("header_len", fmt.Sprintf("a header is 2..%d bytes, not %d", SocketMaxHeaderBytes, headerLength))
	}
	if uint64(len(data)) < 4+headerLength {
		return refuse("header", fmt.Sprintf("the header is cut at %d of %d bytes", len(data)-4, headerLength))
	}
	if uint64(len(data)) < 8+headerLength {
		return refuse("payload_len", "the header is followed by a u32 payload length")
	}
	payloadLength := uint64(binary.BigEndian.Uint32(data[4+headerLength:]))
	if payloadLength > SocketMaxPayloadBytes {
		return refuse("payload_len", fmt.Sprintf("a payload is at most %d bytes, not %d", SocketMaxPayloadBytes, payloadLength))
	}
	end := 8 + headerLength + payloadLength
	if uint64(len(data)) < end {
		return refuse("payload", fmt.Sprintf("the payload is cut at %d of %d bytes", uint64(len(data))-8-headerLength, payloadLength))
	}
	if uint64(len(data)) > end {
		return refuse("", fmt.Sprintf("%d bytes follow the record", uint64(len(data))-end))
	}
	return data[4 : 4+headerLength], data[8+headerLength : end], nil
}

func DecodeSocketHeader(header []byte, direction string) (string, any, Issues) {
	if !utf8.Valid(header) {
		return "", nil, Issues{{Code: CodeInvalidValue, Path: "header", Message: "the header is not UTF-8"}}
	}
	value, err := parseJSON(header)
	if err != nil {
		return "", nil, Issues{{Code: CodeInvalidValue, Path: "header", Message: "the header is not JSON: " + err.Error()}}
	}
	object, ok := value.(map[string]any)
	if !ok {
		return "", nil, Issues{{Code: CodeInvalidValue, Path: "header", Message: "the header is a JSON object"}}
	}
	kind, present := object["type"]
	if !present {
		return "", nil, Issues{{Code: CodeMissingField, Path: "type", Message: "a header names its type"}}
	}
	messageType, ok := kind.(string)
	if !ok {
		return "", nil, Issues{{Code: CodeInvalidValue, Path: "type", Message: "type is a string"}}
	}
	message, issues := ValidateSocketMessage(direction, messageType, header)
	return messageType, message, issues
}

func DecodeSocketRecord(data []byte, direction string) (string, any, []byte, Issues) {
	header, payload, issue := SplitSocketRecord(data)
	if issue != nil {
		return "", nil, nil, Issues{*issue}
	}
	messageType, message, issues := DecodeSocketHeader(header, direction)
	if len(issues) > 0 {
		return "", nil, nil, issues
	}
	if len(payload) > 0 && !slices.Contains(SocketPayloadTypes, messageType) {
		return "", nil, nil, Issues{{Code: CodeInvalidValue, Path: "payload", Message: "a " + messageType + " record carries no payload"}}
	}
	return messageType, message, payload, nil
}

func EncodeSocketRecord(header any, payload []byte) ([]byte, error) {
	encoded, err := CanonicalJSON(header)
	if err != nil {
		return nil, err
	}
	if len(encoded) > SocketMaxHeaderBytes {
		return nil, fmt.Errorf("runstream: a header of %d bytes exceeds %d", len(encoded), SocketMaxHeaderBytes)
	}
	if len(payload) > SocketMaxPayloadBytes {
		return nil, fmt.Errorf("runstream: a payload of %d bytes exceeds %d", len(payload), SocketMaxPayloadBytes)
	}
	record := make([]byte, 0, 8+len(encoded)+len(payload))
	record = binary.BigEndian.AppendUint32(record, uint32(len(encoded)))
	record = append(record, encoded...)
	record = binary.BigEndian.AppendUint32(record, uint32(len(payload)))
	return append(record, payload...), nil
}

func EncodeHostMessage(message any, payload []byte) ([]byte, error) {
	data, err := marshalCompact(message)
	if err != nil {
		return nil, err
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, err
	}
	if _, issues := validateSocketValue(SocketFromHost, head.Type, data); len(issues) > 0 {
		return nil, issues
	}
	if len(payload) > 0 && !slices.Contains(SocketPayloadTypes, head.Type) {
		return nil, fmt.Errorf("runstream: a %s record carries no payload", head.Type)
	}
	return EncodeSocketRecord(json.RawMessage(data), payload)
}

var ErrSocketRecord = errors.New("runstream: seat socket record refused")

func ReadSocketRecord(r io.Reader, maxPayload int) (header, payload []byte, err error) {
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return nil, nil, err
	}
	headerLength := binary.BigEndian.Uint32(length[:])
	if headerLength < 2 || headerLength > SocketMaxHeaderBytes {
		return nil, nil, fmt.Errorf("%w: a header is 2..%d bytes, not %d", ErrSocketRecord, SocketMaxHeaderBytes, headerLength)
	}
	header = make([]byte, headerLength)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, nil, unexpected(err)
	}
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return nil, nil, unexpected(err)
	}
	payloadLength := binary.BigEndian.Uint32(length[:])
	if maxPayload > SocketMaxPayloadBytes || maxPayload < 0 {
		maxPayload = SocketMaxPayloadBytes
	}
	if uint64(payloadLength) > uint64(maxPayload) {
		return nil, nil, fmt.Errorf("%w: a payload of %d bytes, at most %d", ErrSocketRecord, payloadLength, maxPayload)
	}
	payload = make([]byte, payloadLength)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, nil, unexpected(err)
	}
	return header, payload, nil
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func ParseRoutingKey(key string) (uint64, error) {
	if !routingKeyPattern.MatchString(key) {
		return 0, fmt.Errorf("runstream: routing key %q", key)
	}
	return strconv.ParseUint(key, 10, 64)
}

func FormatRoutingKey(key uint64) string { return strconv.FormatUint(key, 10) }
