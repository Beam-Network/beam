package runstream

const SchemaVersion = "run-stream/v1"

const (
	MaxFrameBytes = 16 << 20

	MaxChunkBytes = 1 << 20

	MaxControlBytes = 64 << 10

	MaxGrants = 64

	MaxCauses = 16

	MaxLanes = 16

	MaxCommitBytes = 255

	MaxSeq = 1<<53 - 1
)

const (
	GrantDomain   = "beam.run-stream-grant/v1"
	ReceiptDomain = "beam.run-stream-receipt/v1"
	ChainDomain   = "beam.run-stream-chain/v1"
)

const (
	RecordControl byte = 1
	RecordFrame   byte = 2
	RecordChunk   byte = 3
)

const (
	FlagLast       uint16 = 0x0001
	FlagRetransmit uint16 = 0x0002
	FlagBytesMode  uint16 = 0x0004
	knownFlags            = FlagLast | FlagRetransmit | FlagBytesMode
)

const (
	CarrierInHost    = "in-host"
	CarrierCircuit   = "circuit"
	CarrierWorkerTLS = "worker-tls"
	CarrierPeer      = "peer"
	CarrierRelay     = "relay"
)

var Carriers = []string{CarrierInHost, CarrierCircuit, CarrierWorkerTLS, CarrierPeer, CarrierRelay}

var CarrierRateCaps = map[string]uint64{
	CarrierInHost:    0,
	CarrierCircuit:   1 << 30,
	CarrierWorkerTLS: 256 << 20,
	CarrierPeer:      64 << 20,
	CarrierRelay:     32 << 20,
}

func PairRate(lane LaneConfig, carrier string) uint64 {
	limit := CarrierRateCaps[carrier]
	if lane.RateBytesPerSecond > 0 && (limit == 0 || lane.RateBytesPerSecond < limit) {
		limit = lane.RateBytesPerSecond
	}
	return limit
}

const (
	LostResumeExpired = "resume_expired"
	LostPeerLost      = "peer_lost"
	LostEpochFenced   = "epoch_fenced"
)

var LostReasons = []string{LostResumeExpired, LostPeerLost, LostEpochFenced}

const (
	CloseDone          = "done"
	CloseEpochFenced   = "epoch_fenced"
	CloseGrantRefused  = "grant_refused"
	CloseSeatLost      = "seat_lost"
	CloseStreamUnknown = "stream_unknown"
	CloseProtocolError = "protocol_error"
	CloseRunTerminal   = "run_terminal"
)

var CloseReasons = []string{CloseDone, CloseEpochFenced, CloseGrantRefused, CloseSeatLost, CloseStreamUnknown, CloseProtocolError, CloseRunTerminal}

const (
	TypeHello     = "hello"
	TypePairGrant = "pair_grant"
	TypeOpen      = "open"
	TypeCredit    = "credit"
	TypeReceipt   = "receipt"
	TypeLost      = "lost"
	TypeClose     = "close"

	TypeFrame = "frame"
)

var ControlTypes = []string{TypeHello, TypePairGrant, TypeOpen, TypeCredit, TypeReceipt, TypeLost, TypeClose}
