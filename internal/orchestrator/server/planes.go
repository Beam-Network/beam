package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
	"github.com/Beam-Network/beam/internal/planes"
)

type PlaneControl interface {
	Snapshot() []supervision.Status
	Act(ctx context.Context, name, action string) (supervision.Status, error)
}

var (
	planeDisableWait = 15 * time.Second
	planeDrainWait   = 2 * time.Second
)

func (s *Server) AttachPlanes(control PlaneControl) { s.planes.Store(&control) }

func (s *Server) planeControl(response http.ResponseWriter) PlaneControl {
	control := s.planes.Load()
	if control == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "no plane is supervised: the BeamCore control session is not configured"})
		return nil
	}
	return *control
}

func (s *Server) planeStatus(response http.ResponseWriter, _ *http.Request) {
	if control := s.planeControl(response); control != nil {
		writeJSON(response, http.StatusOK, map[string]any{"planes": control.Snapshot()})
	}
}

func (s *Server) planeAction(response http.ResponseWriter, request *http.Request) {
	control := s.planeControl(response)
	if control == nil {
		return
	}
	action := request.PathValue("action")
	wait := planeDisableWait
	if action == supervision.ActionDrain {
		wait = planeDrainWait
	}
	ctx, cancel := context.WithTimeout(request.Context(), wait)
	defer cancel()
	status, err := control.Act(ctx, request.PathValue("name"), action)
	switch {
	case errors.Is(err, supervision.ErrUnknownPlane):
		writeJSON(response, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, supervision.ErrUnknownAction):
		writeJSON(response, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(response, http.StatusConflict, map[string]any{"error": err.Error(), "plane": status})
	case action == supervision.ActionDrain && status.State == planes.StateDraining:
		writeJSON(response, http.StatusAccepted, map[string]any{"plane": status})
	default:
		writeJSON(response, http.StatusOK, map[string]any{"plane": status})
	}
}
