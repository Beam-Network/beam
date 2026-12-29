package runstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"time"
)

const (
	BatchSchema          = "stream-receipt-batch/v1"
	BatchMediaType       = "application/vnd.beam.stream-receipt-batch.v1+json"
	BatchLeafDomain      = "beam.stream-receipt-leaf/v1"
	BatchNodeDomain      = "beam.stream-receipt-node/v1"
	MaxBatchReceipts     = 65_536
	batchFirstSeqDigits  = 16
	batchOrderSeparator  = "\n"
	batchMinimumReceipts = 1
)

const (
	PeriodSeconds = 60

	periodStartLayout = "2006-01-02T15:04:00Z"
)

type Period struct {
	StartedAt string `json:"started_at"`
	Seconds   uint64 `json:"seconds"`
}

func ReceiptPeriod(t time.Time) uint64 {
	return uint64(t.Unix()/PeriodSeconds) * PeriodSeconds
}

func PeriodOf(start uint64) Period {
	return Period{StartedAt: time.Unix(int64(start), 0).UTC().Format(periodStartLayout), Seconds: PeriodSeconds}
}

func (p Period) Start() (uint64, error) {
	started, err := time.Parse(periodStartLayout, p.StartedAt)
	if err != nil {
		return 0, err
	}
	return uint64(started.Unix()), nil
}

type ReceiptBatch struct {
	Schema   string    `json:"schema"`
	RunID    string    `json:"run_id"`
	SeatID   string    `json:"seat_id"`
	Round    *uint64   `json:"round,omitempty"`
	Period   *Period   `json:"period,omitempty"`
	Receipts []Receipt `json:"receipts"`
}

type BatchArtifact struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MediaType string `json:"media_type"`
}

func batchOrderKey(receipt Receipt) string {
	first := strconv.FormatUint(receipt.Seq[0], 10)
	for len(first) < batchFirstSeqDigits {
		first = "0" + first
	}
	return receipt.Lane + batchOrderSeparator + receipt.FromSeat + batchOrderSeparator + receipt.ToSeat + batchOrderSeparator + receipt.StreamID + batchOrderSeparator + first
}

func SortReceipts(receipts []Receipt) {
	sort.SliceStable(receipts, func(i, j int) bool { return batchOrderKey(receipts[i]) < batchOrderKey(receipts[j]) })
}

func ReceiptLeaf(receipt Receipt) (string, error) {
	receipt.Type = TypeReceipt
	encoded, err := CanonicalJSON(receipt)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(BatchLeafDomain+"\n"), encoded...))
	return hex.EncodeToString(sum[:]), nil
}

func ReceiptBatchRoot(receipts []Receipt) (string, error) {
	tree, err := newReceiptTree(receipts)
	if err != nil {
		return "", err
	}
	return tree.root(), nil
}

func EncodeReceiptBatch(batch ReceiptBatch) ([]byte, error) {
	batch.Schema = BatchSchema
	for index := range batch.Receipts {
		batch.Receipts[index].Type = TypeReceipt
	}
	encoded, err := CanonicalJSON(batch)
	if err != nil {
		return nil, err
	}
	if _, issues := ValidateReceiptBatch(encoded); len(issues) > 0 {
		return nil, issues
	}
	return encoded, nil
}

func ReceiptBatchArtifact(encoded []byte) BatchArtifact {
	sum := sha256.Sum256(encoded)
	return BatchArtifact{SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(encoded)), MediaType: BatchMediaType}
}

var periodStart = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:00Z$`)

var periodSchema = object([]field{
	{"started_at", refined(timestampSchema, periodStart.MatchString, "a period starts on the 60 s clock: a whole minute, UTC (YYYY-MM-DDTHH:MM:00Z)")},
	{"seconds", integer(PeriodSeconds, PeriodSeconds)},
})

var batchSchema = object([]field{
	{"schema", literal(BatchSchema)},
	{"run_id", idField},
	{"seat_id", idField},
	{"round", optional(integer(1, MaxSeq))},
	{"period", optional(periodSchema)},
	{"receipts", arrayBounds(receiptSchema, batchMinimumReceipts, MaxBatchReceipts)},
}, func(c *checker, path string, batch map[string]any) {
	_, round := batch["round"]
	_, period := batch["period"]
	if round == period {
		c.add(CodeInvalidValue, joinPath(path, "round"), "a batch covers a round or a period, exactly one of them")
	}

	var periodStart *uint64
	if span, ok := batch["period"].(map[string]any); ok {
		if started, ok := span["started_at"].(string); ok {
			if start, err := (Period{StartedAt: started}).Start(); err == nil {
				periodStart = &start
			}
		}
	}
	items, _ := batch["receipts"].([]any)
	previous := ""
	for index, item := range items {
		receipt, _ := item.(map[string]any)
		if receipt["sig_receiver"] == nil {
			c.add(CodeInvalidValue, joinPath(path, "receipts."+strconv.Itoa(index)+".sig_receiver"), "a batch holds countersigned receipts")
		}
		data, _ := json.Marshal(receipt)
		var decoded Receipt
		_ = json.Unmarshal(data, &decoded)
		if periodStart != nil && decoded.Period != *periodStart {
			c.add(CodeInvalidValue, joinPath(path, "receipts."+strconv.Itoa(index)+".period"), "a period's batch holds receipts of that period only")
		}
		key := batchOrderKey(decoded)
		if index > 0 && bytes.Compare([]byte(previous), []byte(key)) >= 0 {
			c.add(CodeInvalidValue, joinPath(path, "receipts."+strconv.Itoa(index)), "receipts ordered by lane, sender, receiver, stream and first sequence number, each once")
		}
		previous = key
	}
})

func ValidateReceiptBatch(data []byte) (*ReceiptBatch, Issues) {
	value, err := parseJSON(data)
	if err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: "not JSON: " + err.Error()}}
	}
	c := &checker{}
	batchSchema(c, "", node{value, true})
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	var batch ReceiptBatch
	if err := json.Unmarshal(data, &batch); err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: err.Error()}}
	}
	return &batch, nil
}
