package runs

import (
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const ExchangeSessionKind domain.Kind = "action.exchange"

const exchangeReceiptsPerProgress = 256

const (
	exchangeMaxSeats      = 1_024
	exchangeMaxCrossPeers = 512
)

type exchangeSessionSeat struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	GroupID   string `json:"group_id"`
	Rank      int64  `json:"rank"`
}

type exchangeSessionDetails struct {
	RunID     string                   `json:"run_id"`
	Hotkey    string                   `json:"hotkey"`
	Seats     []exchangeSessionSeat    `json:"seats"`
	Limits    actionrun.ExchangeLimits `json:"limits"`
	ExpiresAt time.Time                `json:"expires_at"`
	Protocols []string                 `json:"protocols,omitempty"`
	Cross     *exchangeCross           `json:"cross,omitempty"`
}

type exchangeCross struct {
	Token       string              `json:"token"`
	PlanVersion uint64              `json:"plan_version"`
	Peers       []exchangeCrossPeer `json:"peers"`
}

type exchangeCrossPeer struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	Hotkey    string `json:"hotkey"`
	WorkerID  string `json:"worker_id"`
	NodeID    string `json:"node_id"`

	Endpoint string `json:"endpoint,omitempty"`
	LaneKey  string `json:"lane_key"`
}

type exchangeSessionOffer = contracts.RoomWorkloadOfferWire[exchangeSessionDetails]

type exchangeProvisioningResult struct {
	Type           string      `json:"type"`
	SchemaVersion  string      `json:"schema_version"`
	Kind           domain.Kind `json:"kind"`
	WorkloadID     string      `json:"workload_id"`
	UnitID         string      `json:"unit_id"`
	Epoch          uint64      `json:"epoch"`
	Attempt        uint64      `json:"attempt"`
	ProvisioningID string      `json:"provisioning_id"`
	WorkerIDs      []string    `json:"worker_ids"`
	Admitted       bool        `json:"admitted"`
	Reason         *string     `json:"reason"`
	ReportedAt     time.Time   `json:"reported_at"`
}

type exchangeProgress struct {
	Type          string                 `json:"type"`
	SchemaVersion string                 `json:"schema_version"`
	Kind          domain.Kind            `json:"kind"`
	WorkloadID    string                 `json:"workload_id"`
	UnitID        string                 `json:"unit_id"`
	Epoch         uint64                 `json:"epoch"`
	Attempt       uint64                 `json:"attempt"`
	WorkerIDs     []string               `json:"worker_ids"`
	ProgressID    string                 `json:"progress_id"`
	ReportedAt    time.Time              `json:"reported_at"`
	Details       exchangeProgressDetail `json:"details"`
}

type exchangeProgressDetail struct {
	Receipts   []runseat.Receipt `json:"receipts"`
	BytesDelta int64             `json:"bytes_delta"`
}

type exchangeResult struct {
	Type          string                          `json:"type"`
	SchemaVersion string                          `json:"schema_version"`
	Kind          domain.Kind                     `json:"kind"`
	WorkloadID    string                          `json:"workload_id"`
	UnitID        string                          `json:"unit_id"`
	Epoch         uint64                          `json:"epoch"`
	Attempt       uint64                          `json:"attempt"`
	WorkerIDs     []string                        `json:"worker_ids"`
	ResultID      string                          `json:"result_id"`
	ReportedAt    time.Time                       `json:"reported_at"`
	Details       exchangeResultDetail            `json:"details"`
	Failures      []contracts.RoomWorkloadFailure `json:"failures"`
}

type exchangeResultDetail struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

type exchangeSession struct {
	offer exchangeSessionOffer

	pending bool

	closing bool

	reclosing bool

	workerIDs []string

	receipts                      []runseat.Receipt
	receiptBase, persistedThrough int64
	progressSeq                   int64
	files                         int64
	bytes                         int64
}
