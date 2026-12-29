package runstream

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	AuditDomain          = "beam.stream-audit/v1"
	AuditExportSchema    = "stream-audit-frames/v1"
	AuditExportMediaType = "application/vnd.beam.stream-audit-frames.v1"

	MaxAuditFrames = 64

	MaxAuditIndexBytes = 64 << 20

	MaxReceiptFrames = 65_536

	maxBatchDepth = 16
)

type AuditFrame struct {
	Position uint64 `json:"position"`
	StreamID string `json:"stream_id"`
	Seq      uint64 `json:"seq"`
}

func AuditDraw(seed, merkleRoot, lane, from, to string, frames uint64, sampleRate float64) []uint64 {
	if frames == 0 || frames > MaxSeq {
		return nil
	}
	sum := sha256.Sum256([]byte(AuditDomain + "\n" + seed + "\n" + merkleRoot + "\n" + lane + "\n" + from + "\n" + to))
	base := hex.EncodeToString(sum[:])
	u := float64(auditWord(base+"\ncount")>>11) / (1 << 53)

	drawn := math.Floor(float64(sampleRate*float64(frames)) + u)
	if !(drawn >= 1) {
		return nil
	}
	count := int(min(drawn, MaxAuditFrames, float64(frames)))
	seen := map[uint64]bool{}
	positions := make([]uint64, 0, count)
	for index := 0; len(positions) < count; index++ {
		position := auditWord(base+"\n"+strconv.Itoa(index)) % frames
		if !seen[position] {
			seen[position] = true
			positions = append(positions, position)
		}
	}
	slices.Sort(positions)
	return positions
}

func auditWord(text string) uint64 {
	sum := sha256.Sum256([]byte(text))
	return binary.BigEndian.Uint64(sum[:8])
}

type AuditExportIndex struct {
	Schema   string `json:"schema"`
	RunID    string `json:"run_id"`
	Lane     string `json:"lane"`
	FromSeat string `json:"from_seat"`
	ToSeat   string `json:"to_seat"`

	ReceiptsSequence uint64 `json:"receipts_sequence"`
	MerkleRoot       string `json:"merkle_root"`
	BatchReceipts    int    `json:"batch_receipts"`

	Receipts []AuditReceipt `json:"receipts"`

	Frames      []AuditExportFrame `json:"frames"`
	Unavailable []uint64           `json:"unavailable"`
}

type AuditReceipt struct {
	Receipt Receipt     `json:"receipt"`
	Index   int         `json:"index"`
	Path    []string    `json:"path"`
	Lost    [][2]uint64 `json:"lost"`
}

type AuditExportFrame struct {
	Position     uint64           `json:"position"`
	Receipt      int              `json:"receipt"`
	StreamID     string           `json:"stream_id"`
	Seq          uint64           `json:"seq"`
	PayloadBytes uint64           `json:"payload_bytes"`
	PrevHead     string           `json:"prev_head"`
	Chain        []AuditChainItem `json:"chain"`
}

type AuditChainItem struct {
	Header        string `json:"header"`
	PayloadSHA256 string `json:"payload_sha256"`
}

var nonNegativeSchema = integer(0, MaxSeq)

var auditIndexSchema = object([]field{
	{"schema", literal(AuditExportSchema)},
	{"run_id", idField},
	{"lane", laneSchema},
	{"from_seat", idField},
	{"to_seat", idField},
	{"receipts_sequence", integer(1, MaxSeq)},
	{"merkle_root", sha256Schema},
	{"batch_receipts", integer(1, MaxBatchReceipts)},
	{"receipts", arrayBounds(object([]field{
		{"receipt", receiptSchema},
		{"index", nonNegativeSchema},
		{"path", array(sha256Schema, maxBatchDepth)},
		{"lost", array(seqRange, MaxReceiptFrames)},
	}), 1, MaxBatchReceipts)},
	{"frames", array(object([]field{
		{"position", nonNegativeSchema},
		{"receipt", nonNegativeSchema},
		{"stream_id", hex16Schema},
		{"seq", seqSchema},
		{"payload_bytes", integer(0, MaxFrameBytes)},
		{"prev_head", sha256Schema},
		{"chain", arrayBounds(object([]field{
			{"header", str(`^(?:[0-9a-f]{2})+$`, -1)},
			{"payload_sha256", sha256Schema},
		}), 1, MaxReceiptFrames)},
	}), MaxAuditFrames)},
	{"unavailable", array(nonNegativeSchema, MaxAuditFrames)},
}, auditIndexRules)

func auditIndexRules(c *checker, path string, index map[string]any) {
	receipts, _ := index["receipts"].([]any)
	batchReceipts, _ := number(node{index["batch_receipts"], true})
	previous := -1.0
	for at, item := range receipts {
		entry, _ := item.(map[string]any)
		receipt, _ := entry["receipt"].(map[string]any)
		if receipt["lane"] != index["lane"] || receipt["from_seat"] != index["from_seat"] || receipt["to_seat"] != index["to_seat"] {
			c.add(CodeInvalidValue, joinPath(path, fmt.Sprintf("receipts.%d.receipt", at)), "a receipt of the audited pair")
		}
		position, _ := number(node{entry["index"], true})
		if position >= batchReceipts || (at > 0 && previous >= position) {
			c.add(CodeInvalidValue, joinPath(path, fmt.Sprintf("receipts.%d.index", at)), "receipts in batch order, within the batch")
		}
		previous = position
	}
	frames, _ := index["frames"].([]any)
	seen := map[string]bool{}
	unique := true
	before := -1.0
	for at, item := range frames {
		frame, _ := item.(map[string]any)
		receipt, _ := number(node{frame["receipt"], true})
		if receipt >= float64(len(receipts)) {
			c.add(CodeInvalidValue, joinPath(path, fmt.Sprintf("frames.%d.receipt", at)), "an index into receipts")
		}
		position, _ := number(node{frame["position"], true})
		if at > 0 && before >= position {
			c.add(CodeInvalidValue, joinPath(path, fmt.Sprintf("frames.%d.position", at)), "frames by position ascending, each once")
		}
		before = position
		value, _ := frame["position"].(json.Number)
		unique = unique && !seen[string(value)]
		seen[string(value)] = true
	}
	unavailable, _ := index["unavailable"].([]any)
	for _, item := range unavailable {
		value, _ := item.(json.Number)
		unique = unique && !seen[string(value)]
		seen[string(value)] = true
	}
	if !unique {
		c.add(CodeInvalidValue, joinPath(path, "unavailable"), "sampled positions must be unique")
	}
}

type AuditPayload struct {
	Bytes  uint64
	SHA256 [32]byte
}

func ReadAuditExport(r io.Reader, size int64) (*AuditExportIndex, []AuditPayload, Issues) {
	fail := func(path, message string) Issues {
		return Issues{{Code: CodeInvalidValue, Path: path, Message: message}}
	}
	if size < 4 {
		return nil, nil, fail("index_len", "an export starts with a u32 index length")
	}
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, nil, fail("index_len", "an export starts with a u32 index length")
	}
	length := int64(binary.BigEndian.Uint32(prefix[:]))
	if length < 2 || length > MaxAuditIndexBytes || size < 4+length {
		return nil, nil, fail("index_len", fmt.Sprintf("an index of %d bytes", length))
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, nil, fail("index_len", fmt.Sprintf("an index of %d bytes", length))
	}
	value, err := parseJSON(data)
	if err != nil || !utf8.Valid(data) {
		return nil, nil, fail("index", "the index is UTF-8 JSON")
	}
	c := &checker{}
	auditIndexSchema(c, "", node{value, true})
	if len(c.issues) > 0 {
		issues := make(Issues, len(c.issues))
		for at, issue := range c.issues {
			if issue.Code == CodeUnknownField {
				issue.Path = parentPath(issue.Path)
			}
			issue.Code = CodeInvalidValue
			issues[at] = issue
		}
		return nil, nil, issues
	}
	var index AuditExportIndex
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, nil, fail("index", err.Error())
	}
	declared := uint64(0)
	for _, frame := range index.Frames {
		declared += frame.PayloadBytes
	}
	if rest := uint64(size - 4 - length); declared != rest {
		return nil, nil, fail("payloads", fmt.Sprintf("the payloads take %d bytes, the export has %d", declared, rest))
	}
	payloads := make([]AuditPayload, len(index.Frames))
	for at, frame := range index.Frames {
		hash := sha256.New()
		if _, err := io.CopyN(hash, r, int64(frame.PayloadBytes)); err != nil {
			return nil, nil, fail("payloads", fmt.Sprintf("payload %d: %v", at, err))
		}
		payloads[at].Bytes = frame.PayloadBytes
		hash.Sum(payloads[at].SHA256[:0])
	}
	return &index, payloads, nil
}

func parentPath(path string) string {
	if at := strings.LastIndexByte(path, '.'); at >= 0 {
		return path[:at]
	}
	return ""
}

func WriteAuditExport(w io.Writer, index *AuditExportIndex, payloads [][]byte) (int64, error) {
	if len(payloads) != len(index.Frames) {
		return 0, errors.New("runstream: an export carries one payload per frame")
	}
	for at, frame := range index.Frames {
		if uint64(len(payloads[at])) != frame.PayloadBytes {
			return 0, fmt.Errorf("runstream: frame %d's payload is %d bytes, its index says %d", at, len(payloads[at]), frame.PayloadBytes)
		}
	}
	encoded, err := EncodeAuditIndex(index)
	if err != nil {
		return 0, err
	}
	return writeAuditExport(w, encoded, payloads)
}

func writeAuditExport(w io.Writer, encoded []byte, payloads [][]byte) (int64, error) {
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(encoded)))
	written := int64(0)
	for _, part := range append([][]byte{prefix[:], encoded}, payloads...) {
		count, err := w.Write(part)
		written += int64(count)
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

var errAuditIndexTooLarge = errors.New("runstream: an export index above its bound")

func EncodeAuditIndex(index *AuditExportIndex) ([]byte, error) {
	index.Schema = AuditExportSchema
	encoded, err := CanonicalJSON(index)
	if err != nil {
		return nil, err
	}
	if len(encoded) > MaxAuditIndexBytes {
		return nil, fmt.Errorf("%w: %d bytes (at most %d)", errAuditIndexTooLarge, len(encoded), MaxAuditIndexBytes)
	}
	value, err := parseJSON(encoded)
	if err != nil {
		return nil, err
	}
	c := &checker{}
	auditIndexSchema(c, "", node{value, true})
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	return encoded, nil
}

type AuditFrameRef struct {
	StreamID string
	Seq      uint64
	Receipt  int
}

func AuditFrameAt(receipts []AuditReceipt, position uint64) (AuditFrameRef, bool) {
	left := position
	for at, entry := range receipts {
		receipt := entry.Receipt
		if left >= receipt.Frames {
			left -= receipt.Frames
			continue
		}
		ranges := slices.Clone(entry.Lost)
		slices.SortStableFunc(ranges, func(a, b [2]uint64) int {
			switch {
			case a[0] < b[0]:
				return -1
			case a[0] > b[0]:
				return 1
			}
			return 0
		})
		seq := receipt.Seq[0]
		for _, gap := range ranges {
			if gap[1] < seq {
				continue
			}
			if gap[0] > seq {
				if delivered := gap[0] - seq; left < delivered {
					break
				} else {
					left -= delivered
				}
			}
			seq = gap[1] + 1
		}
		if found := seq + left; found >= seq && found <= receipt.Seq[1] {
			return AuditFrameRef{StreamID: receipt.StreamID, Seq: found, Receipt: at}, true
		}
		return AuditFrameRef{}, false
	}
	return AuditFrameRef{}, false
}

type receiptTree [][]string

func newReceiptTree(receipts []Receipt) (receiptTree, error) {
	if len(receipts) == 0 {
		return nil, fmt.Errorf("runstream: a batch holds at least %d receipt", batchMinimumReceipts)
	}
	level := make([]string, len(receipts))
	for index, receipt := range receipts {
		leaf, err := ReceiptLeaf(receipt)
		if err != nil {
			return nil, err
		}
		level[index] = leaf
	}
	tree := receiptTree{level}
	for len(level) > 1 {
		next := make([]string, 0, (len(level)+1)/2)
		for index := 0; index < len(level); index += 2 {
			if index+1 == len(level) {
				next = append(next, level[index])
				continue
			}
			next = append(next, receiptNode(level[index], level[index+1]))
		}
		tree = append(tree, next)
		level = next
	}
	return tree, nil
}

func receiptNode(left, right string) string {
	sum := sha256.Sum256([]byte(BatchNodeDomain + "\n" + left + "\n" + right))
	return hex.EncodeToString(sum[:])
}

func (tree receiptTree) root() string { return tree[len(tree)-1][0] }

func (tree receiptTree) path(index int) []string {
	path := []string{}
	at := index
	for _, level := range tree[:len(tree)-1] {
		sibling := at + 1
		if at%2 == 1 {
			sibling = at - 1
		}
		if sibling < len(level) {
			path = append(path, level[sibling])
		}
		at /= 2
	}
	return path
}

func ReceiptBatchPath(receipts []Receipt, index int) ([]string, error) {
	if index < 0 || index >= len(receipts) {
		return nil, fmt.Errorf("runstream: no receipt %d in a batch of %d", index, len(receipts))
	}
	tree, err := newReceiptTree(receipts)
	if err != nil {
		return nil, err
	}
	return tree.path(index), nil
}

func VerifyReceiptPath(receipt Receipt, index, count int, path []string, root string) bool {
	if index < 0 || index >= count {
		return false
	}
	node, err := ReceiptLeaf(receipt)
	if err != nil {
		return false
	}
	at, size, used := index, count, 0
	for size > 1 {
		if carried := at == size-1 && size%2 == 1; !carried {
			if used >= len(path) {
				return false
			}
			sibling := path[used]
			used++
			if at%2 == 0 {
				node = receiptNode(node, sibling)
			} else {
				node = receiptNode(sibling, node)
			}
		}
		at /= 2
		size = (size + 1) / 2
	}
	return used == len(path) && node == root
}

type AuditRow struct {
	RunID      string   `json:"run_id"`
	Lane       string   `json:"lane"`
	From       string   `json:"from"`
	To         string   `json:"to"`
	Receipts   uint64   `json:"receipts"`
	Frames     uint64   `json:"frames"`
	MerkleRoot string   `json:"merkle_root"`
	Positions  []uint64 `json:"positions"`
}

func VerifyAuditExport(index *AuditExportIndex, payloads []AuditPayload, row AuditRow) []string {
	problems := []string{}
	if index.RunID != row.RunID || index.Lane != row.Lane || index.FromSeat != row.From || index.ToSeat != row.To || index.ReceiptsSequence != row.Receipts {
		problems = append(problems, "the export names another row")
	}
	if index.MerkleRoot != row.MerkleRoot {
		problems = append(problems, "the export names another batch")
	}
	frames, overflow := uint64(0), false
	for at, entry := range index.Receipts {
		if at > 0 && entry.Index != index.Receipts[at-1].Index+1 {
			problems = append(problems, fmt.Sprintf("receipt %d does not follow receipt %d in the batch", at, at-1))
		}
		if entry.Receipt.SigReceiver == nil {
			problems = append(problems, fmt.Sprintf("receipt %d is not countersigned", at))
		}
		if !VerifyReceiptPath(entry.Receipt, entry.Index, index.BatchReceipts, entry.Path, row.MerkleRoot) {
			problems = append(problems, fmt.Sprintf("receipt %d is not in the batch", at))
		}
		overflow = overflow || frames+entry.Receipt.Frames < frames
		frames += entry.Receipt.Frames
	}
	if overflow || frames != row.Frames {
		problems = append(problems, "the export's receipts count other frames than the row")
	}
	listed := make([]uint64, 0, len(index.Frames)+len(index.Unavailable))
	for _, frame := range index.Frames {
		listed = append(listed, frame.Position)
	}
	listed = append(listed, index.Unavailable...)
	slices.Sort(listed)
	drawn := slices.Clone(row.Positions)
	slices.Sort(drawn)
	if !slices.Equal(listed, drawn) {
		problems = append(problems, "the export lists other positions than the draw")
	}
	for at, frame := range index.Frames {
		if problem := verifyAuditFrame(index, payloads, at, frame); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

func verifyAuditFrame(index *AuditExportIndex, payloads []AuditPayload, at int, frame AuditExportFrame) string {
	mapped, found := AuditFrameAt(index.Receipts, frame.Position)
	if !found || mapped.StreamID != frame.StreamID || mapped.Seq != frame.Seq || mapped.Receipt != frame.Receipt {
		return fmt.Sprintf("frame %d is not the frame at position %d", at, frame.Position)
	}
	receipt := index.Receipts[frame.Receipt].Receipt
	if at >= len(payloads) || payloads[at].Bytes != frame.PayloadBytes || hex.EncodeToString(payloads[at].SHA256[:]) != frame.Chain[0].PayloadSHA256 {
		return fmt.Sprintf("frame %d's payload is not its first chain item's", at)
	}
	head, err := decodeHead(frame.PrevHead)
	if err != nil {
		return fmt.Sprintf("frame %d's chain breaks at sequence number %d", at, frame.Seq)
	}
	seq := frame.Seq
	for _, item := range frame.Chain {
		header, errHeader := hex.DecodeString(item.Header)
		digest, errDigest := decodeHead(item.PayloadSHA256)
		decoded, size, issues := DecodeHeader(header)
		if errHeader != nil || errDigest != nil || len(issues) > 0 || size != len(header) || decoded.Seq != seq {
			return fmt.Sprintf("frame %d's chain breaks at sequence number %d", at, seq)
		}
		head = ChainStep(head, header, digest)
		seq++
	}
	if seq-1 != receipt.Seq[1] || hex.EncodeToString(head[:]) != receipt.ChainHead {
		return fmt.Sprintf("frame %d's chain does not reach its receipt's head", at)
	}
	return ""
}

func decodeHead(text string) ([32]byte, error) {
	var head [32]byte
	data, err := hex.DecodeString(text)
	if err != nil || len(data) != len(head) {
		return head, errors.New("not a SHA-256")
	}
	copy(head[:], data)
	return head, nil
}
