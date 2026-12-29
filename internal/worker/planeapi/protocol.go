package planeapi

import (
	"encoding/json"
	"errors"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const MaxFrameBytes = 16 << 20

const (
	SocketEnvironment = "BEAM_WORKER_PLANE_SOCKET"

	SecretEnvironment = "BEAM_WORKER_PLANE_SECRET"
)

var ErrPlaneGone = errors.New("plane process is gone")

type Request struct {
	Spec       domain.Spec        `json:"spec"`
	Checkpoint *domain.Checkpoint `json:"checkpoint,omitempty"`

	Resumed bool `json:"resumed,omitempty"`
}

const (
	EventProgress   = "progress"
	EventCheckpoint = "checkpoint"
	EventResult     = "result"
	EventError      = "error"
)

type Event struct {
	Type       string             `json:"type"`
	Progress   map[string]string  `json:"progress,omitempty"`
	Checkpoint *domain.Checkpoint `json:"checkpoint,omitempty"`
	Result     *domain.Result     `json:"result,omitempty"`
	Error      string             `json:"error,omitempty"`
}

func (e Event) Terminal() bool { return e.Type == EventResult || e.Type == EventError }

const (
	FrameConfigure = "configure"
	FrameValidate  = "validate"
	FrameExtend    = "extend"
	FrameExecute   = "execute"
	FrameCancel    = "cancel"
	FrameCredit    = "credit"
	FrameDrain     = "drain"

	FrameMedia = "media"

	FrameRelay = "relay"

	FrameHello    = "hello"
	FrameReady    = "ready"
	FrameFailed   = "failed"
	FrameReply    = "reply"
	FrameEvent    = "event"
	FrameCapacity = "capacity"
	FramePing     = "ping"
)

type Frame struct {
	Type    string            `json:"type"`
	ID      string            `json:"id,omitempty"`
	Hello   *Hello            `json:"hello,omitempty"`
	Config  json.RawMessage   `json:"config,omitempty"`
	Request *Request          `json:"request,omitempty"`
	Event   *Event            `json:"event,omitempty"`
	Media   *wcp.MediaControl `json:"media,omitempty"`

	Capacity *mediacontracts.WorkerCapacity `json:"capacity,omitempty"`

	Error string `json:"error,omitempty"`

	Credit int `json:"credit,omitempty"`

	Relay *RelayMessage `json:"relay,omitempty"`

	Extension *domain.Extension `json:"extension,omitempty"`
	Extended  *domain.Spec      `json:"extended,omitempty"`
}

const (
	RelayBind   = "bind"
	RelayUnbind = "unbind"
	RelayOpen   = "open"
	RelayOpened = "opened"
	RelayData   = "data"
	RelayClose  = "close"
)

type RelayMessage struct {
	Link   string                             `json:"link"`
	Op     string                             `json:"op"`
	Hotkey string                             `json:"hotkey,omitempty"`
	Open   *contracts.StorageProbeRelayOpen   `json:"open,omitempty"`
	Opened *contracts.StorageProbeRelayOpened `json:"opened,omitempty"`
	Data   *contracts.StorageProbeRelayData   `json:"data,omitempty"`
	Close  *contracts.StorageProbeRelayClose  `json:"close,omitempty"`
}

type Hello struct {
	Plane   string `json:"plane"`
	Secret  string `json:"secret"`
	PID     int    `json:"pid"`
	Version string `json:"version,omitempty"`
}
