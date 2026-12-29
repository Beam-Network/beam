package runcontrol

import "fmt"

const (
	EntryStreamExported = "stream.exported"

	MaxAuditFrames = 64
)

type AuditExport struct {
	HostHeader
	SeatID    string         `json:"seat_id"`
	Epoch     int64          `json:"epoch"`
	Lane      string         `json:"lane"`
	To        string         `json:"to"`
	Receipts  int64          `json:"receipts"`
	Batch     ArtifactDigest `json:"batch"`
	Positions []int64        `json:"positions"`
}

type AuditFrame struct {
	Position int64  `json:"position"`
	StreamID string `json:"stream_id"`
	Seq      int64  `json:"seq"`
}

type StreamExported struct {
	SeatID   string          `json:"seat_id"`
	Lane     string          `json:"lane"`
	To       string          `json:"to"`
	Receipts int64           `json:"receipts"`
	Frames   []AuditFrame    `json:"frames"`
	Artifact *ArtifactDigest `json:"artifact"`
}

var (
	auditFrames = array(object(
		req("position", nonNegativeInt),
		req("stream_id", str(0, -1, `^[a-f0-9]{32}$`)),
		req("seq", positiveInt),
	), 0, MaxAuditFrames)

	auditExportSchema = refine(object(fields(hostBase("audit_export"), []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("lane", runName),
		req("to", runID),
		req("receipts", positiveInt),
		req("batch", artifactDigest),
		req("positions", array(nonNegativeInt, 1, MaxAuditFrames)),
	})...), func(c *checker, path string, value any) {
		message := dict(value)
		if message["to"] == message["seat_id"] {
			c.fail(InvalidValue, at(path, "to"), "a pair of two seats")
		}
		positions := list(message["positions"])
		for index := 1; index < len(positions); index++ {
			before, _ := numberValue(positions[index-1])
			after, _ := numberValue(positions[index])
			if before >= after {
				c.fail(InvalidValue, atIndex(at(path, "positions"), index), "positions ascending, each once")
			}
		}
	})

	streamExportedPayload = payload([]field{
		req("seat_id", runID),
		req("lane", runName),
		req("to", runID),
		req("receipts", positiveInt),
		req("frames", auditFrames),
		req("artifact", nullable(artifactDigest)),
	})
)

func streamExportedRules(c *checker, payloadPath string, body map[string]any) {
	frames := list(body["frames"])
	keys := make([]any, len(frames))
	for index, raw := range frames {
		frame := dict(raw)
		if index > 0 {
			before, _ := numberValue(dict(frames[index-1])["position"])
			after, _ := numberValue(frame["position"])
			if before >= after {
				c.fail(InvalidValue, at(atIndex(at(payloadPath, "frames"), index), "position"), "frames by position ascending, each once")
			}
		}
		seq, _ := numberValue(frame["seq"])
		keys[index] = fmt.Sprintf("%v\n%v", frame["stream_id"], seq)
	}
	checkUnique(c, at(payloadPath, "frames"), keys, "frames (stream, sequence number)")
	if body["to"] == body["seat_id"] {
		c.fail(InvalidValue, at(payloadPath, "to"), "a pair of two seats")
	}
	if (len(frames) == 0) != (body["artifact"] == nil) {
		c.fail(InvalidValue, at(payloadPath, "artifact"), "an export holds the frames it lists, and none without one")
	}
}
