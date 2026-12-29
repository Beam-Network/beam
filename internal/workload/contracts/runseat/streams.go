package runseat

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

const StreamsCapability = "run.streams"

const CircuitReverseCapability = "circuit.reverse"

const CircuitRelayCapability = "circuit.relay"

const CircuitCrossCapability = "circuit.cross"

const LaneKeyDomain = "beam.worker-lane-key/v1"

const StreamProtocol = "beam.run.stream/1"

const RunStreamsMountPath = "run-streams"

func LaneKeySeed(runLogSeed []byte, runID, workerID string) []byte {
	mac := hmac.New(sha256.New, runLogSeed)
	mac.Write([]byte(LaneKeyDomain + "\n" + runID + "\n" + workerID))
	return mac.Sum(nil)
}

func LanePublicKey(seed []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
}

type Streams struct {
	runcontrol.SeatOfferStreams
	LaneKey string `json:"lane_key"`
}

func (streams Streams) Validate() error {
	if streams.EngineKey.KeyID == "" {
		return errors.New("the seat's streams name the engine key")
	}
	if key, err := base64.StdEncoding.DecodeString(streams.EngineKey.PublicKey); err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("the engine key is a base64 Ed25519 public key")
	}
	if seed, err := hex.DecodeString(streams.LaneKey); err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("the lane key is a hex Ed25519 seed")
	}
	if len(streams.Lanes) > runstream.MaxLanes || len(streams.Collectives) > runstream.MaxCollectives {
		return errors.New("a lane seat runs at most 16 lanes and 16 lane collectives")
	}
	if len(streams.Lanes)+len(streams.Collectives) == 0 {
		return errors.New("a lane seat runs a lane or a lane collective")
	}
	for name, lane := range streams.Lanes {
		if lane.From == "" || lane.To == "" || name == "" {
			return errors.New("every lane names its roles")
		}
	}
	return nil
}

func (streams Streams) CollectiveSpecs() []runstream.CollectiveSpec {
	specs := make([]runstream.CollectiveSpec, 0, len(streams.Collectives))
	for name, collective := range streams.Collectives {
		specs = append(specs, runstream.CollectiveSpec{Name: name, Group: collective.Group, Op: collective.Op, MaxBytes: uint64(collective.MaxBytes)})
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	return specs
}

func (streams Streams) CollectiveRules() map[string]runcontrol.CollectiveRule {
	rules := make(map[string]runcontrol.CollectiveRule, len(streams.Collectives))
	for name, collective := range streams.Collectives {
		rules[name] = runcontrol.CollectiveRule{Group: collective.Group, By: collective.By}
	}
	return rules
}

func (streams Streams) LaneRules() map[string]runcontrol.LaneRule {
	rules := make(map[string]runcontrol.LaneRule, len(streams.Lanes))
	for name, lane := range streams.Lanes {
		rules[name] = runcontrol.LaneRule{From: lane.From, To: lane.To, Pair: lane.Pair}
	}
	return rules
}

type BookedReceipt struct {
	Receipt runstream.Receipt `json:"receipt"`
	Out     bool              `json:"out"`
}

type StreamReceiptsEvent struct {
	Round    int64           `json:"round,omitempty"`
	Period   uint64          `json:"period,omitempty"`
	Receipts []BookedReceipt `json:"receipts"`
}

const MaxReceiptsByStreamEvent = 256

type HoldArtifact struct {
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`

	Data string `json:"data"`
}

const MaxHeldBatchBytes = 512 << 10

type LaneAttach struct {
	RunID     string  `json:"run_id"`
	SeatID    string  `json:"seat_id"`
	AttemptID string  `json:"attempt_id"`
	Workspace string  `json:"workspace"`
	Streams   Streams `json:"streams"`
}

type LaneStreams struct {
	RunID     string                 `json:"run_id"`
	SeatID    string                 `json:"seat_id"`
	AttemptID string                 `json:"attempt_id"`
	Streams   runcontrol.SeatStreams `json:"streams"`
	Peers     map[string]LanePeer    `json:"peers"`

	Circuit string `json:"circuit,omitempty"`
}

type LanePeer struct {
	NodeID  string `json:"node_id"`
	LaneKey string `json:"lane_key"`
}

type LaneMount struct {
	Runtime     *runcontrol.SeatEndpoint `json:"runtime,omitempty"`
	Unavailable string                   `json:"unavailable,omitempty"`
}

type LaneSeat struct {
	RunID         string `json:"run_id"`
	SeatID        string `json:"seat_id"`
	AttemptID     string `json:"attempt_id"`
	Flush         bool   `json:"flush,omitempty"`
	ThroughPeriod uint64 `json:"through_period,omitempty"`
}

type LaneState struct {
	Receipts []BookedReceipt `json:"receipts"`
	Breach   string          `json:"breach,omitempty"`
}

type LaneHandoff struct {
	RunID     string `json:"run_id"`
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	RequestID string `json:"request_id"`
	ForSeat   string `json:"for_seat,omitempty"`
	Path      string `json:"path,omitempty"`
}

type LaneExported struct {
	Path string `json:"path"`
}

type LaneAudit struct {
	RunID     string  `json:"run_id"`
	SeatID    string  `json:"seat_id"`
	AttemptID string  `json:"attempt_id"`
	MessageID string  `json:"message_id"`
	Lane      string  `json:"lane"`
	To        string  `json:"to"`
	Receipts  int64   `json:"receipts"`
	Positions []int64 `json:"positions"`
	Batch     string  `json:"batch"`
}

type LaneAuditExported struct {
	Path   string                  `json:"path,omitempty"`
	Frames []runcontrol.AuditFrame `json:"frames"`
}

func LaneAuditPath(messageID string) string {
	return ".beam/audits/" + messageID
}

func LaneSocketPath(workspace string) string {
	return filepath.Join(workspace, filepath.FromSlash(runcontrol.SeatSocketPath))
}

func (attach LaneAttach) ValidateWorkspace(scratchRoot string) error {
	if attach.RunID == "" || attach.SeatID == "" || attach.AttemptID == "" || strings.ContainsAny(attach.AttemptID, "/\\") {
		return errors.New("a lane seat names its run, seat and attempt")
	}
	if attach.Workspace != WorkspaceDirectory(scratchRoot, attach.AttemptID) {
		return errors.New("a lane seat's workspace is its seat workspace under the Worker's scratch root")
	}
	return nil
}
