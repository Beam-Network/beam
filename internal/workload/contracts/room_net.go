package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

const (
	RoomNetDirectCapability = "room.net.direct.v1"
	RoomNetRuntimeSchema    = "room-net-runtime/v1"
	RoomNetALPN             = "beam-room-net/1"
	RoomNetQUICTransport    = "worker_quic"

	RoomNetPathProtocol = "room.net"

	RoomNetDatagramProtocol = "net-datagram/v1"
)

const (
	RoomNetMTU = 1280

	RoomNetRecordHeaderBytes = 1 + 8 + 8

	RoomNetRecordTagBytes = 16

	RoomNetMinDatagramBytes = RoomNetRecordHeaderBytes + RoomNetRecordTagBytes

	RoomNetMaxDatagramBytes = RoomNetMTU + RoomNetRecordHeaderBytes + RoomNetRecordTagBytes

	RoomNetMinHeartbeatTimeoutMS = RoomStreamMinHeartbeatTimeoutMS
	RoomNetMaxHeartbeatTimeoutMS = RoomStreamMaxHeartbeatTimeoutMS

	RoomNetMaxLease = 65 * time.Minute

	RoomNetMaxMemberRegions = 2
)

const (
	RoomNetEnded = "ended"

	RoomNetWorkerFailed = "worker_failed"

	RoomNetExpired = "expired"
)

const (
	RoomNetTargetJoining   = RoomStreamTargetJoining
	RoomNetTargetActive    = RoomStreamTargetActive
	RoomNetTargetCompleted = RoomStreamTargetCompleted
	RoomNetTargetDropped   = RoomStreamTargetDropped
	RoomNetTargetFailed    = RoomStreamTargetFailed

	RoomNetReasonTargetJoinTimeout = RoomStreamReasonTargetJoinTimeout
)

type NetUnitDetails struct {
	SessionID string `json:"session_id"`

	Protocol string `json:"protocol"`

	HeartbeatTimeoutMS int64 `json:"heartbeat_timeout_ms"`

	MemberRegions []string `json:"member_regions,omitempty"`
}

type NetDefinitionDetails = NetUnitDetails

func (v NetUnitDetails) Validate() error {
	if strings.TrimSpace(v.SessionID) == "" {
		return errors.New("invalid room.net details: session_id is required")
	}
	if v.Protocol != RoomNetDatagramProtocol {
		return errors.New("invalid room.net details: protocol must be net-datagram/v1")
	}
	if v.HeartbeatTimeoutMS < RoomNetMinHeartbeatTimeoutMS || v.HeartbeatTimeoutMS > RoomNetMaxHeartbeatTimeoutMS {
		return errors.New("invalid room.net heartbeat_timeout_ms")
	}
	if len(v.MemberRegions) > RoomNetMaxMemberRegions {
		return errors.New("room.net names at most two member regions")
	}
	for _, region := range v.MemberRegions {
		if !slices.Contains(mediacontracts.BroadRegions, region) {
			return fmt.Errorf("unknown room.net member region %q", region)
		}
	}
	return nil
}

func ValidateRoomNetPair(sourceMemberID string, targetMemberIDs []string) error {
	if sourceMemberID == "" || len(targetMemberIDs) != 1 || targetMemberIDs[0] == "" || targetMemberIDs[0] == sourceMemberID {
		return errors.New("room.net relays exactly one pair: its source member and one other target")
	}
	return nil
}

func ValidateRoomNetDefinition(sourceMemberID string, targetMemberIDs []string, capacity RoomCapacityRequirement,
	details NetUnitDetails, expiresAt, now time.Time) error {
	if capacity != (RoomCapacityRequirement{Capability: RoomNetDirectCapability, Units: 1}) {
		return errors.New("room.net requires one room.net.direct.v1 capacity unit")
	}
	if err := ValidateRoomNetPair(sourceMemberID, targetMemberIDs); err != nil {
		return err
	}
	if expiresAt.After(now.Add(RoomNetMaxLease)) {
		return errors.New("a room.net lease lasts at most one hour")
	}
	return details.Validate()
}

type RoomNetRuntime struct {
	SchemaVersion        string                  `json:"schema_version"`
	WorkloadID           string                  `json:"workload_id"`
	UnitID               string                  `json:"unit_id"`
	Epoch                uint64                  `json:"epoch"`
	Attempt              uint64                  `json:"attempt"`
	WorkerID             string                  `json:"worker_id"`
	Capability           string                  `json:"capability"`
	Transport            string                  `json:"transport"`
	QUICAddress          string                  `json:"quic_address"`
	ALPN                 string                  `json:"alpn"`
	TLSCertificateSHA256 string                  `json:"tls_certificate_sha256"`
	MaxDatagramBytes     int                     `json:"max_datagram_bytes"`
	ExpiresAt            time.Time               `json:"expires_at"`
	SourceAccessToken    string                  `json:"source_access_token"`
	TargetAccessTokens   []RoomStreamTargetToken `json:"target_access_tokens"`
}

func (runtime RoomNetRuntime) Validate(identity RoomWorkloadIdentity, targetMemberIDs []string, now time.Time) error {
	if runtime.SchemaVersion != RoomNetRuntimeSchema || runtime.WorkloadID != identity.WorkloadID ||
		runtime.UnitID != identity.UnitID || runtime.Epoch != identity.Epoch || runtime.Attempt != identity.Attempt ||
		runtime.WorkerID != identity.WorkerID || runtime.Capability != RoomNetDirectCapability ||
		runtime.Transport != RoomNetQUICTransport || runtime.ALPN != RoomNetALPN ||
		runtime.MaxDatagramBytes != RoomNetMaxDatagramBytes || !ValidRoomNetQUICAddress(runtime.QUICAddress) {
		return errors.New("invalid room.net runtime")
	}
	if !lowerHexSHA256(runtime.TLSCertificateSHA256) {
		return errors.New("invalid room.net runtime TLS fingerprint")
	}
	if runtime.ExpiresAt.IsZero() || !now.Before(runtime.ExpiresAt) || runtime.ExpiresAt.After(identity.ExpiresAt) {
		return errors.New("room.net runtime expiry is outside the workload lease")
	}
	if err := ValidateRoomNetPair(identity.SourceMemberID, targetMemberIDs); err != nil {
		return err
	}
	if len(runtime.TargetAccessTokens) != 1 {
		return errors.New("room.net runtime carries exactly one target token")
	}
	return validateRoleTokens("net", runtime.SourceAccessToken, runtime.TargetAccessTokens, targetMemberIDs)
}

func ValidRoomNetQUICAddress(address string) bool {
	if len(address) > 300 || strings.ContainsAny(address, "/?#@ \t\r\n") {
		return false
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return false
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 || strconv.Itoa(number) != port {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified()
	}
	return !strings.ContainsAny(host, ":[]")
}

type RoomNetDirectionCounters struct {
	Packets int64 `json:"packets"`
	Bytes   int64 `json:"bytes"`
	Dropped int64 `json:"dropped"`
}

func (c RoomNetDirectionCounters) valid() bool {
	return c.Packets >= 0 && c.Bytes >= 0 && c.Dropped >= 0
}

type RoomNetCounters struct {
	SourceToTarget RoomNetDirectionCounters `json:"source_to_target"`
	TargetToSource RoomNetDirectionCounters `json:"target_to_source"`
}

func (c RoomNetCounters) Validate() error {
	if !c.SourceToTarget.valid() || !c.TargetToSource.valid() {
		return errors.New("negative room.net counter")
	}
	return nil
}

func (c RoomNetCounters) Bytes() int64 {
	return c.SourceToTarget.Bytes + c.TargetToSource.Bytes
}

type RoomNetTargetState struct {
	TargetMemberID string  `json:"target_member_id"`
	State          string  `json:"state"`
	Reason         *string `json:"reason"`
}

func ValidateRoomNetTargets(targets []RoomNetTargetState, target string, minimum int) error {
	if len(targets) < minimum || len(targets) > 1 {
		return errors.New("room.net reports the state of its one target")
	}
	for _, state := range targets {
		switch state.State {
		case RoomNetTargetJoining, RoomNetTargetActive, RoomNetTargetCompleted, RoomNetTargetDropped, RoomNetTargetFailed:
		default:
			return errors.New("invalid room.net target state")
		}
		if state.TargetMemberID == "" || state.TargetMemberID != target ||
			(state.Reason != nil && (*state.Reason == "" || len(*state.Reason) > 512)) {
			return errors.New("invalid room.net target")
		}
	}
	return nil
}

type NetProgressDetails struct {
	SourceToTarget *RoomNetDirectionCounters `json:"source_to_target,omitempty"`
	TargetToSource *RoomNetDirectionCounters `json:"target_to_source,omitempty"`
	Targets        []RoomNetTargetState      `json:"targets,omitempty"`
	Runtime        *RoomNetRuntime           `json:"runtime,omitempty"`
}

func NewNetProgress(counters RoomNetCounters, target RoomNetTargetState) NetProgressDetails {
	return NetProgressDetails{SourceToTarget: &counters.SourceToTarget, TargetToSource: &counters.TargetToSource,
		Targets: []RoomNetTargetState{target}}
}

func (v NetProgressDetails) MarshalJSON() ([]byte, error) {
	if v.Runtime != nil {
		return json.Marshal(struct {
			Runtime *RoomNetRuntime `json:"runtime"`
		}{v.Runtime})
	}
	counters := v.Counters()
	targets := v.Targets
	if targets == nil {
		targets = []RoomNetTargetState{}
	}
	return json.Marshal(struct {
		RoomNetCounters
		Targets []RoomNetTargetState `json:"targets"`
	}{counters, targets})
}

func (v NetProgressDetails) Counters() RoomNetCounters {
	var counters RoomNetCounters
	if v.SourceToTarget != nil {
		counters.SourceToTarget = *v.SourceToTarget
	}
	if v.TargetToSource != nil {
		counters.TargetToSource = *v.TargetToSource
	}
	return counters
}

func ValidateRoomNetProgress(details NetProgressDetails, target string) error {
	if details.Runtime != nil {
		if details.SourceToTarget != nil || details.TargetToSource != nil || details.Targets != nil {
			return errors.New("room.net progress carries either a runtime or counters")
		}
		return nil
	}
	if details.SourceToTarget == nil || details.TargetToSource == nil {
		return errors.New("room.net progress carries a runtime or the counters of both directions")
	}
	if err := details.Counters().Validate(); err != nil {
		return err
	}
	return ValidateRoomNetTargets(details.Targets, target, 1)
}

type NetResultDetails struct {
	RoomNetCounters
	Targets        []RoomNetTargetState `json:"targets"`
	TerminalReason string               `json:"terminal_reason"`
}

func (v NetResultDetails) MarshalJSON() ([]byte, error) {
	type wire NetResultDetails
	if v.Targets == nil {
		v.Targets = []RoomNetTargetState{}
	}
	return json.Marshal(wire(v))
}

func ValidateRoomNetResult(details NetResultDetails, target string) error {
	if !ValidRoomNetTerminalReason(details.TerminalReason) {
		return errors.New("invalid room.net terminal reason")
	}
	if err := details.RoomNetCounters.Validate(); err != nil {
		return err
	}
	return ValidateRoomNetTargets(details.Targets, target, 0)
}

func ValidRoomNetTerminalReason(reason string) bool {
	return reason == RoomNetEnded || reason == RoomNetWorkerFailed || reason == RoomNetExpired
}

type NetStatusDetails struct {
	RoomNetCounters
	Worker RoomNetCounters `json:"worker"`
}

func (v NetStatusDetails) Validate() error {
	if err := v.RoomNetCounters.Validate(); err != nil {
		return err
	}
	return v.Worker.Validate()
}
