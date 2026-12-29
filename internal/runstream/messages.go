package runstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
)

type PairGrant struct {
	Type        string `json:"type"`
	RunID       string `json:"run_id"`
	Epoch       uint64 `json:"epoch"`
	Lane        string `json:"lane"`
	FromSeat    string `json:"from_seat"`
	ToSeat      string `json:"to_seat"`
	Carrier     string `json:"carrier"`
	NotAfter    string `json:"not_after"`
	EngineKeyID string `json:"engine_key_id"`
	Signature   string `json:"signature"`
}

type Hello struct {
	Type          string      `json:"type"`
	SchemaVersion string      `json:"schema_version"`
	RunID         string      `json:"run_id"`
	FromHost      string      `json:"from_host"`
	ToHost        string      `json:"to_host"`
	Carrier       string      `json:"carrier"`
	Nonce         string      `json:"nonce"`
	Grants        []PairGrant `json:"grants"`
}

type Open struct {
	Type           string  `json:"type"`
	Lane           string  `json:"lane"`
	FromSeat       string  `json:"from_seat"`
	ToSeat         string  `json:"to_seat"`
	Epoch          uint64  `json:"epoch"`
	StreamID       string  `json:"stream_id"`
	ResumeAfterSeq *uint64 `json:"resume_after_seq,omitempty"`
}

type Credit struct {
	Type            string `json:"type"`
	Lane            string `json:"lane"`
	FromSeat        string `json:"from_seat"`
	ToSeat          string `json:"to_seat"`
	StreamID        string `json:"stream_id"`
	Frames          uint64 `json:"frames"`
	Bytes           uint64 `json:"bytes"`
	AckedThroughSeq uint64 `json:"acked_through_seq"`
}

type Receipt struct {
	Type        string    `json:"type"`
	Lane        string    `json:"lane"`
	FromSeat    string    `json:"from_seat"`
	ToSeat      string    `json:"to_seat"`
	StreamID    string    `json:"stream_id"`
	Seq         [2]uint64 `json:"seq"`
	Period      uint64    `json:"period"`
	Frames      uint64    `json:"frames"`
	Bytes       uint64    `json:"bytes"`
	Units       uint64    `json:"units"`
	ChainHead   string    `json:"chain_head"`
	SigSender   string    `json:"sig_sender"`
	SigReceiver *string   `json:"sig_receiver"`
}

type Lost struct {
	Type      string    `json:"type"`
	Lane      string    `json:"lane"`
	FromSeat  string    `json:"from_seat"`
	ToSeat    string    `json:"to_seat"`
	StreamID  string    `json:"stream_id"`
	Seq       [2]uint64 `json:"seq"`
	Reason    string    `json:"reason"`
	ChainHead string    `json:"chain_head"`
}

type Close struct {
	Type     string `json:"type"`
	Lane     string `json:"lane"`
	FromSeat string `json:"from_seat"`
	ToSeat   string `json:"to_seat"`
	StreamID string `json:"stream_id"`
	Reason   string `json:"reason"`
}

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	hostIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,159}$`)
	laneName      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

var (
	idSchema        = str(`^[A-Za-z0-9][A-Za-z0-9_-]*$`, 128)
	idField         = func(c *checker, path string, n node) status { return minLength(c, path, n, idSchema) }
	laneSchema      = str(`^[a-z][a-z0-9-]{0,31}$`, -1)
	hostIDSchema    = str(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,159}$`, -1)
	hex16Schema     = str(`^[a-f0-9]{32}$`, -1)
	sha256Schema    = str(`^[a-f0-9]{64}$`, -1)
	signatureSchema = str(`^[A-Za-z0-9+/]{86}==$`, -1)
	timestampSchema = refined(
		str(`^\d{4}-(0[1-9]|1[0-2])-(0[1-9]|[12]\d|3[01])T([01]\d|2[0-3]):[0-5]\d:[0-5]\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`, -1),
		dayExists, "the day does not exist in that month")
	epochSchema    = integer(1, MaxSeq)
	seqSchema      = integer(1, MaxSeq)
	positionSchema = integer(0, MaxSeq)
	countSchema    = integer(0, MaxSeq)
	carrierSchema  = enum(Carriers...)
	seqRange       = pairRange(seqSchema)
)

func minLength(c *checker, path string, n node, inner schema) status {
	result := inner(c, path, n)
	if text, ok := n.value.(string); ok && text == "" {
		c.add(CodeInvalidValue, path, "at least 1 character")
		result = max2(result, dirty)
	}
	return result
}

func dayExists(value string) bool {
	if len(value) < 10 {
		return true
	}
	year, errYear := strconv.Atoi(value[0:4])
	month, errMonth := strconv.Atoi(value[5:7])
	day, errDay := strconv.Atoi(value[8:10])
	if errYear != nil || errMonth != nil || errDay != nil {
		return true
	}
	days := 31
	switch month {
	case 2:
		days = 28
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			days = 29
		}
	case 4, 6, 9, 11:
		days = 30
	}
	return day <= days
}

func pairFields() []field {
	return []field{{"lane", laneSchema}, {"from_seat", idField}, {"to_seat", idField}}
}

var grantSchema = object([]field{
	{"type", literal(TypePairGrant)},
	{"run_id", idField},
	{"epoch", epochSchema},
	{"lane", laneSchema},
	{"from_seat", idField},
	{"to_seat", idField},
	{"carrier", carrierSchema},
	{"not_after", timestampSchema},
	{"engine_key_id", idField},
	{"signature", signatureSchema},
})

var helloSchema = object([]field{
	{"type", literal(TypeHello)},
	{"schema_version", literal(SchemaVersion)},
	{"run_id", idField},
	{"from_host", hostIDSchema},
	{"to_host", hostIDSchema},
	{"carrier", carrierSchema},
	{"nonce", hex16Schema},
	{"grants", array(grantSchema, MaxGrants)},
}, func(c *checker, path string, hello map[string]any) {
	seen := map[string]bool{}
	grants, _ := hello["grants"].([]any)
	for index, value := range grants {
		grant, _ := value.(map[string]any)
		at := joinPath(joinPath(path, "grants"), strconv.Itoa(index))
		if grant["run_id"] != hello["run_id"] {
			c.add(CodeInvalidValue, joinPath(at, "run_id"), "a grant of this run")
		}
		if grant["carrier"] != hello["carrier"] {
			c.add(CodeInvalidValue, joinPath(at, "carrier"), "a grant for this link's carrier")
		}
		pair := fmt.Sprint(grant["lane"], "\n", grant["from_seat"], "\n", grant["to_seat"], "\n", canonicalNumber(grant["epoch"]))
		if seen[pair] {
			c.add(CodeInvalidValue, at, "each pair and epoch once")
		}
		seen[pair] = true
	}
})

func canonicalNumber(value any) string {
	if n, ok := number(node{value, true}); ok {
		return strconv.FormatFloat(n, 'g', -1, 64)
	}
	return fmt.Sprint(value)
}

var openSchema = object(append([]field{{"type", literal(TypeOpen)}}, append(pairFields(),
	field{"epoch", epochSchema},
	field{"stream_id", hex16Schema},
	field{"resume_after_seq", optional(positionSchema)},
)...))

var creditSchema = object(append([]field{{"type", literal(TypeCredit)}}, append(pairFields(),
	field{"stream_id", hex16Schema},
	field{"frames", positionSchema},
	field{"bytes", countSchema},
	field{"acked_through_seq", positionSchema},
)...), func(c *checker, path string, credit map[string]any) {
	acked, _ := number(node{credit["acked_through_seq"], true})
	frames, _ := number(node{credit["frames"], true})
	if acked > frames {
		c.add(CodeInvalidValue, joinPath(path, "acked_through_seq"), "acked_through_seq ≤ frames")
	}
})

func checkReceiptCounts(c *checker, path string, receipt map[string]any) {
	seq, _ := receipt["seq"].([]any)
	if len(seq) < 2 {
		return
	}
	first, _ := number(node{seq[0], true})
	last, _ := number(node{seq[1], true})
	frames, _ := number(node{receipt["frames"], true})
	if first <= last && frames > last-first+1 {
		c.add(CodeInvalidValue, joinPath(path, "frames"), "at most one frame per sequence number of the range")
	}
}

func receiptPeriodSchema(c *checker, path string, n node) status {
	result := integer(0, MaxSeq)(c, path, n)
	if value, ok := number(n); result != aborted && ok && math.Mod(value, PeriodSeconds) != 0 {
		c.add(CodeInvalidValue, path, "a receipt period starts on the 60 s clock (a multiple of 60 Unix seconds)")
		return dirty
	}
	return result
}

func receiptBodyFields() []field {
	return append(pairFields(),
		field{"stream_id", hex16Schema},
		field{"seq", seqRange},
		field{"period", receiptPeriodSchema},
		field{"frames", countSchema},
		field{"bytes", countSchema},
		field{"units", countSchema},
		field{"chain_head", sha256Schema},
	)
}

var receiptSchema = object(append(append([]field{{"type", literal(TypeReceipt)}}, receiptBodyFields()...),
	field{"sig_sender", signatureSchema},
	field{"sig_receiver", nullable(signatureSchema)},
), checkReceiptCounts)

var lostSchema = object(append([]field{{"type", literal(TypeLost)}}, append(pairFields(),
	field{"stream_id", hex16Schema},
	field{"seq", seqRange},
	field{"reason", enum(LostReasons...)},
	field{"chain_head", sha256Schema},
)...))

var closeSchema = object(append([]field{{"type", literal(TypeClose)}}, append(pairFields(),
	field{"stream_id", hex16Schema},
	field{"reason", enum(CloseReasons...)},
)...))

var maxU64 = new(big.Int).SetUint64(^uint64(0))

var (
	u64Schema  = str(`^(0|[1-9][0-9]{0,19})$`, -1)
	u64Pattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,19})$`)
)

var frameHeaderSchema = object([]field{
	{"seq", seqSchema},
	{"key", refined(u64Schema, func(key string) bool {
		if !u64Pattern.MatchString(key) {
			return true
		}
		value, _ := new(big.Int).SetString(key, 10)
		return value.Cmp(maxU64) <= 0
	}, "a u64")},
	{"len", integer(0, MaxFrameBytes)},
	{"flags", object([]field{{"last", boolean()}, {"retransmit", boolean()}, {"bytes_mode", boolean()}})},
	{"causes", array(object([]field{{"lane_idx", integer(0, MaxLanes-1)}, {"seq", seqSchema}}), MaxCauses)},
	{"commit", str(`^(?:[a-f0-9]{2})*$`, 2*MaxCommitBytes)},
	{"units", integer(0, 1<<32-1)},
}, func(c *checker, path string, header map[string]any) {
	flags, _ := header["flags"].(map[string]any)
	if bytesMode, _ := flags["bytes_mode"].(bool); bytesMode && header["commit"] != "" {
		c.add(CodeInvalidValue, joinPath(path, "commit"), "a bytes-mode frame carries no commit")
	}
})

var schemas = map[string]schema{
	TypeHello:     helloSchema,
	TypePairGrant: grantSchema,
	TypeOpen:      openSchema,
	TypeCredit:    creditSchema,
	TypeReceipt:   receiptSchema,
	TypeLost:      lostSchema,
	TypeClose:     closeSchema,
	TypeFrame:     frameHeaderSchema,
}

func ValidateMessage(messageType string, data []byte) (any, Issues) {
	if _, issues := validateValue(messageType, data); len(issues) > 0 {
		return nil, issues
	}
	var target any
	switch messageType {
	case TypeHello:
		target = &Hello{}
	case TypePairGrant:
		target = &PairGrant{}
	case TypeOpen:
		target = &Open{}
	case TypeCredit:
		target = &Credit{}
	case TypeReceipt:
		target = &Receipt{}
	case TypeLost:
		target = &Lost{}
	case TypeClose:
		target = &Close{}
	case TypeFrame:
		var view FrameHeaderView
		if err := json.Unmarshal(data, &view); err != nil {
			return nil, Issues{{Code: CodeInvalidValue, Message: err.Error()}}
		}
		header, err := view.Header()
		if err != nil {
			return nil, Issues{{Code: CodeInvalidValue, Message: err.Error()}}
		}
		return &header, nil
	}
	if err := json.Unmarshal(data, target); err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: err.Error()}}
	}
	return target, nil
}

func DecodeControl(data []byte) (any, Issues) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: "not a JSON object"}}
	}
	if head.Type == TypeFrame || schemas[head.Type] == nil {
		return nil, Issues{{Code: CodeTypeMismatch, Path: "type", Message: fmt.Sprintf("%q is not a run-stream/v1 control message", head.Type)}}
	}
	return ValidateMessage(head.Type, data)
}

func EncodeControl(message any) ([]byte, error) {
	var messageType string
	switch message.(type) {
	case *Hello:
		messageType = TypeHello
	case *PairGrant:
		messageType = TypePairGrant
	case *Open:
		messageType = TypeOpen
	case *Credit:
		messageType = TypeCredit
	case *Receipt:
		messageType = TypeReceipt
	case *Lost:
		messageType = TypeLost
	case *Close:
		messageType = TypeClose
	default:
		return nil, fmt.Errorf("runstream: %T is not a control message", message)
	}
	data, err := marshalCompact(message)
	if err != nil {
		return nil, err
	}
	if _, issues := validateValue(messageType, data); len(issues) > 0 {
		return nil, issues
	}
	return data, nil
}

func marshalCompact(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
