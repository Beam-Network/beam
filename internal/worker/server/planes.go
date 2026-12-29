package server

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	PlaneModeProcess = "process"

	PlaneModeIntegrated = "integrated"
)

const (
	PlaneEnable  = "enable"
	PlaneDisable = "disable"
	PlaneDrain   = "drain"
)

type PlaneStatus struct {
	Name string `json:"name"`

	Mode string `json:"mode"`

	State  string    `json:"state"`
	Reason string    `json:"reason,omitempty"`
	Since  time.Time `json:"since,omitzero"`

	Capabilities []string `json:"capabilities"`
	Advertised   []string `json:"advertised"`

	Restarts  int    `json:"restarts"`
	Crashes   int    `json:"crashes"`
	LastError string `json:"last_error,omitempty"`

	PID int `json:"pid,omitempty"`

	Cgroup string `json:"cgroup,omitempty"`

	MemoryMax int64 `json:"memory_max,omitempty"`
	CPUMax    int64 `json:"cpu_max_millis,omitempty"`

	Operable bool `json:"operable"`
}

type PlanesReply struct {
	Planes []PlaneStatus `json:"planes"`
}

type PlaneReply struct {
	Plane   PlaneStatus `json:"plane"`
	Pending bool        `json:"pending,omitempty"`
}

var (
	ErrUnknownPlane = errors.New("no such plane")

	ErrPlaneNotOperable = errors.New("the plane cannot be operated at runtime")
)

type Planes interface {
	PlaneStatuses() []PlaneStatus

	EnablePlane(name string) (PlaneStatus, error)

	DisablePlane(ctx context.Context, name string) (PlaneStatus, error)

	DrainPlane(ctx context.Context, name string, timeout time.Duration, wait bool) (status PlaneStatus, pending bool, err error)
}

func (s *Server) AttachPlanes(planes Planes) { s.planes = planes }

const planeOperationTimeout = 2 * time.Minute

func (s *Server) planeStatuses(response http.ResponseWriter, _ *http.Request) {
	if s.planes == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "this Worker runs no plane operator"})
		return
	}
	statuses := s.planes.PlaneStatuses()
	if statuses == nil {
		statuses = []PlaneStatus{}
	}
	writeJSON(response, http.StatusOK, PlanesReply{Planes: statuses})
}

func (s *Server) operatePlane(response http.ResponseWriter, request *http.Request) {
	if s.planes == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "this Worker runs no plane operator"})
		return
	}
	name, operation := request.PathValue("name"), request.PathValue("operation")
	var (
		status  PlaneStatus
		pending bool
		err     error
	)
	switch operation {
	case PlaneEnable:
		status, err = s.planes.EnablePlane(name)
	case PlaneDisable:
		ctx, cancel := context.WithTimeout(request.Context(), planeOperationTimeout)
		status, err = s.planes.DisablePlane(ctx, name)
		cancel()
	case PlaneDrain:
		query := request.URL.Query()
		var timeout time.Duration
		if value := query.Get("timeout"); value != "" {
			parsed, parseErr := time.ParseDuration(value)
			if parseErr != nil || parsed <= 0 {
				writeError(response, http.StatusBadRequest, errors.New("timeout must be a positive duration (30m)"))
				return
			}
			timeout = parsed
		}

		wait := query.Get("wait") == "true" || query.Get("wait") == "1"
		status, pending, err = s.planes.DrainPlane(request.Context(), name, timeout, wait)
	default:
		writeError(response, http.StatusNotFound, errors.New("unknown plane operation "+operation+" (enable, disable or drain)"))
		return
	}
	switch {
	case errors.Is(err, ErrUnknownPlane):
		writeError(response, http.StatusNotFound, err)
	case err != nil:
		writeJSON(response, http.StatusConflict, map[string]any{"error": err.Error(), "plane": status})
	case pending:
		writeJSON(response, http.StatusAccepted, PlaneReply{Plane: status, Pending: true})
	default:
		writeJSON(response, http.StatusOK, PlaneReply{Plane: status})
	}
}
