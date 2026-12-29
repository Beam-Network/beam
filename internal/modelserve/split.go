package modelserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const (
	SplitSlice = "slice"
	SplitHead  = "head"
)

const SeatSocketPath = ".beam/seat.sock"

const (
	MinKVBudgetMiB = 16
	MaxKVBudgetMiB = 1 << 20
)

func KVBudgetMiB(kvBytes int64) int64 {
	if kvBytes <= 0 {
		return 0
	}
	return min(max((kvBytes-1)>>20+1, MinKVBudgetMiB), MaxKVBudgetMiB)
}

var seatIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

type ServeSeat struct {
	SeatID string

	Mode string

	KVBudgetMiB int64

	Workspace string
}

func (seat *ServeSeat) validate() error {
	if seat.Mode != SplitSlice && seat.Mode != SplitHead {
		return errors.New("modelserve: a serve seat's mode is slice or head")
	}
	if !seatIDPattern.MatchString(seat.SeatID) {
		return errors.New("modelserve: a serve seat's id is invalid")
	}
	if seat.KVBudgetMiB != 0 && seat.Mode != SplitSlice {
		return errors.New("modelserve: only a slice has a KV budget")
	}
	if seat.KVBudgetMiB != 0 && (seat.KVBudgetMiB < MinKVBudgetMiB || seat.KVBudgetMiB > MaxKVBudgetMiB) {
		return fmt.Errorf("modelserve: a slice's KV budget is %d to %d MiB", MinKVBudgetMiB, MaxKVBudgetMiB)
	}
	if !filepath.IsAbs(seat.Workspace) {
		return errors.New("modelserve: a serve seat's workspace must be an absolute folder")
	}
	return nil
}

func (seat *ServeSeat) servedBy(manifest Manifest) error {
	if manifest.Split == nil || !contains(manifest.Split.Modes, seat.Mode) {
		return failf(CodeInputInvalid, false, "the program does not serve split mode %s (catalog.predict.split.modes)", seat.Mode)
	}
	return nil
}

func (seat *ServeSeat) splitOptions(options map[string]json.RawMessage) map[string]json.RawMessage {
	result := make(map[string]json.RawMessage, len(options)+1)
	for key, value := range options {
		result[key] = value
	}
	result["split"] = seat.split(options["split"])
	return result
}

func (seat *ServeSeat) split(given json.RawMessage) json.RawMessage {
	var conversations json.RawMessage
	if seat.Mode == SplitHead && len(given) > 0 {
		var fields map[string]json.RawMessage
		if json.Unmarshal(given, &fields) == nil {
			conversations = fields["maxConversations"]
		}
	}
	split, _ := json.Marshal(struct {
		Mode             string          `json:"mode"`
		SeatID           string          `json:"seatId"`
		KVBudgetMiB      int64           `json:"kvBudgetMiB,omitempty"`
		MaxConversations json.RawMessage `json:"maxConversations,omitempty"`
	}{seat.Mode, seat.SeatID, seat.KVBudgetMiB, conversations})
	return split
}

var serviceFolders = []string{rpcDir, outDir, "tmp", "cache", "hf", "model", "model-base", jobsDir, mediaFramesDir}

func clearServiceFolders(workspace string) {
	for _, folder := range serviceFolders {
		_ = os.RemoveAll(filepath.Join(workspace, folder))
	}
}
