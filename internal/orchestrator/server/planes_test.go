package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
	"github.com/Beam-Network/beam/internal/planes"
)

type fakePlanes struct {
	states map[string]planes.State
	acted  []string
	fail   error
}

func (f *fakePlanes) Snapshot() []supervision.Status {
	return []supervision.Status{{Name: "media", State: f.states["media"]}, {Name: "runs", State: f.states["runs"]}}
}

func (f *fakePlanes) Act(_ context.Context, name, action string) (supervision.Status, error) {
	f.acted = append(f.acted, name+"/"+action)
	if _, ok := f.states[name]; !ok {
		return supervision.Status{}, fmt.Errorf("%w: %s", supervision.ErrUnknownPlane, name)
	}
	switch action {
	case supervision.ActionEnable, supervision.ActionDisable, supervision.ActionDrain:
	default:
		return supervision.Status{}, supervision.ErrUnknownAction
	}
	if f.fail != nil {
		return supervision.Status{Name: name, State: f.states[name]}, f.fail
	}
	if action == supervision.ActionDrain {
		f.states[name] = planes.StateDraining
	}
	return supervision.Status{Name: name, State: f.states[name]}, nil
}

func TestPlaneRoutes(t *testing.T) {
	server := New("orch", nil)
	handler := server.Handler()
	call := func(method, path string) (int, map[string]any) {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		var body map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &body)
		return recorder.Code, body
	}
	if code, _ := call(http.MethodGet, "/v1/orchestrator/planes"); code != http.StatusNotImplemented {
		t.Fatalf("no supervision: %d", code)
	}
	fake := &fakePlanes{states: map[string]planes.State{"media": planes.StateReady, "runs": planes.StateReady}}
	server.AttachPlanes(fake)
	code, body := call(http.MethodGet, "/v1/orchestrator/planes")
	if listed, _ := body["planes"].([]any); code != http.StatusOK || len(listed) != 2 {
		t.Fatalf("status: %d %v", code, body)
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/v1/orchestrator/planes/media/disable", http.StatusOK},
		{"/v1/orchestrator/planes/runs/drain", http.StatusAccepted},
		{"/v1/orchestrator/planes/nope/enable", http.StatusNotFound},
		{"/v1/orchestrator/planes/media/restart", http.StatusBadRequest},
	} {
		if code, body := call(http.MethodPost, tc.path); code != tc.code {
			t.Fatalf("POST %s: %d %v, want %d", tc.path, code, body, tc.code)
		}
	}
	fake.fail = errors.New("plane media is draining; enable it once it is disabled")
	if code, body := call(http.MethodPost, "/v1/orchestrator/planes/media/enable"); code != http.StatusConflict || body["plane"] == nil {
		t.Fatalf("refused action: %d %v", code, body)
	}
	if code, _ := call(http.MethodGet, "/v1/orchestrator/planes/media/disable"); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET of an action: %d", code)
	}
}
