package runcontrol

const (
	EntryCloneExported = "clone.exported"
	EntryCloneImported = "clone.imported"
)

type CloneExport struct {
	HostHeader
	SeatID    string `json:"seat_id"`
	Epoch     int64  `json:"epoch"`
	RequestID string `json:"request_id"`
	ForSeat   string `json:"for_seat"`
}

type CloneImport struct {
	HostHeader
	SeatID    string      `json:"seat_id"`
	Epoch     int64       `json:"epoch"`
	Self      Endpoint    `json:"self"`
	RequestID string      `json:"request_id"`
	FromSeat  string      `json:"from_seat"`
	Path      string      `json:"path"`
	Artifact  ArtifactRef `json:"artifact"`
}

type CloneExported struct {
	SeatID    string         `json:"seat_id"`
	RequestID string         `json:"request_id"`
	ForSeat   string         `json:"for_seat"`
	Artifact  ArtifactDigest `json:"artifact"`
}

type CloneImported struct {
	SeatID    string         `json:"seat_id"`
	RequestID string         `json:"request_id"`
	FromSeat  string         `json:"from_seat"`
	Artifact  ArtifactDigest `json:"artifact"`
}

var (
	cloneExportSchema = refine(object(fields(hostBase("clone_export"), []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("request_id", runID),
		req("for_seat", runID),
	})...), func(c *checker, path string, value any) {
		message := dict(value)
		if message["for_seat"] == message["seat_id"] {
			c.fail(InvalidValue, at(path, "for_seat"), "a seat clones another seat")
		}
	})

	cloneImportSchema = refine(object(fields(hostBase("clone_import"), []field{
		req("seat_id", runID),
		req("epoch", epoch),
		req("self", transferEndpoint),
		req("request_id", runID),
		req("from_seat", runID),
		req("path", workspacePath),
		req("artifact", artifactRef),
	})...), func(c *checker, path string, value any) {
		message := dict(value)
		if message["from_seat"] == message["seat_id"] {
			c.fail(InvalidValue, at(path, "from_seat"), "a seat clones another seat")
		}
		checkSelf(c, path, message)
		if self := dict(message["self"]); self["kind"] == "seat" {
			checkHeldBy(c, at(path, "artifact"), dict(message["artifact"]), self["seat_id"], self["backend"])
		}
	})

	cloneExportedPayload = payload([]field{
		req("seat_id", runID), req("request_id", runID), req("for_seat", runID), req("artifact", artifactDigest),
	})
	cloneImportedPayload = payload([]field{
		req("seat_id", runID), req("request_id", runID), req("from_seat", runID), req("artifact", artifactDigest),
	})
)

func cloneEntryRules(c *checker, payloadPath, kind string, body map[string]any) {
	other := "for_seat"
	if kind == EntryCloneImported {
		other = "from_seat"
	}
	if body["seat_id"] == body[other] {
		c.fail(InvalidValue, at(payloadPath, other), "a seat clones another seat")
	}
}
