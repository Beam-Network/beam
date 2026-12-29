package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type fakePlanes struct {
	mu    sync.Mutex
	calls []string
	media PlaneStatus
}

func (f *fakePlanes) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakePlanes) PlaneStatuses() []PlaneStatus {
	return []PlaneStatus{f.media, {Name: "transfer", Mode: PlaneModeIntegrated, State: "ready"}}
}

func (f *fakePlanes) find(name string) (PlaneStatus, error) {
	switch name {
	case "media":
		return f.media, nil
	case "transfer":
		return PlaneStatus{Name: "transfer", Mode: PlaneModeIntegrated}, fmt.Errorf("%w: integrated", ErrPlaneNotOperable)
	}
	return PlaneStatus{}, fmt.Errorf("%w: %s", ErrUnknownPlane, name)
}

func (f *fakePlanes) EnablePlane(name string) (PlaneStatus, error) {
	f.record("enable " + name)
	status, err := f.find(name)
	status.State = "starting"
	return status, err
}

func (f *fakePlanes) DisablePlane(ctx context.Context, name string) (PlaneStatus, error) {
	if _, ok := ctx.Deadline(); !ok {
		return PlaneStatus{}, errors.New("disable without a deadline")
	}
	f.record("disable " + name)
	status, err := f.find(name)
	status.State = "disabled"
	return status, err
}

func (f *fakePlanes) DrainPlane(ctx context.Context, name string, timeout time.Duration, wait bool) (PlaneStatus, bool, error) {
	_, bounded := ctx.Deadline()
	f.record(fmt.Sprintf("drain %s timeout=%s wait=%t bounded=%t", name, timeout, wait, bounded))
	status, err := f.find(name)
	if wait {
		status.State = "disabled"
		return status, false, err
	}
	status.State = "draining"
	return status, true, err
}

func planesServer(t *testing.T, planes Planes) *httptest.Server {
	t.Helper()
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	workerServer, err := New(identity, nil, engine, governor, store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if planes != nil {
		workerServer.AttachPlanes(planes)
	}
	server := httptest.NewServer(workerServer.Handler())
	t.Cleanup(server.Close)
	return server
}

func call(t *testing.T, server *httptest.Server, method, path, token string, into any) int {
	t.Helper()
	request, _ := http.NewRequest(method, server.URL+path, nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if into != nil {
		if err := json.NewDecoder(response.Body).Decode(into); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return response.StatusCode
}

func TestPlanesAPI(t *testing.T) {
	planes := &fakePlanes{media: PlaneStatus{Name: "media", Mode: PlaneModeProcess, State: "ready", PID: 77,
		Capabilities: []string{"room.media"}, Advertised: []string{"room.media"}, Operable: true}}
	server := planesServer(t, planes)

	if code := call(t, server, http.MethodGet, "/v1/worker/planes", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/disable", "wrong", nil); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	var list PlanesReply
	if code := call(t, server, http.MethodGet, "/v1/worker/planes", "secret", &list); code != http.StatusOK ||
		len(list.Planes) != 2 || list.Planes[0].Name != "media" || list.Planes[0].PID != 77 || !list.Planes[0].Operable {
		t.Fatalf("status %d: %+v", code, list)
	}

	var reply PlaneReply
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/enable", "secret", &reply); code != http.StatusOK || reply.Plane.State != "starting" {
		t.Fatalf("enable %d: %+v", code, reply)
	}
	reply = PlaneReply{}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/disable", "secret", &reply); code != http.StatusOK || reply.Plane.State != "disabled" {
		t.Fatalf("disable %d: %+v", code, reply)
	}
	reply = PlaneReply{}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/drain", "secret", &reply); code != http.StatusAccepted ||
		!reply.Pending || reply.Plane.State != "draining" {
		t.Fatalf("drain %d: %+v", code, reply)
	}
	reply = PlaneReply{}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/drain?wait=true&timeout=90s", "secret", &reply); code != http.StatusOK ||
		reply.Pending || reply.Plane.State != "disabled" {
		t.Fatalf("drain and wait %d: %+v", code, reply)
	}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/drain?timeout=soon", "secret", nil); code != http.StatusBadRequest {
		t.Fatalf("bad timeout: %d", code)
	}
	var failure map[string]any
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/transfer/disable", "secret", &failure); code != http.StatusConflict ||
		!strings.Contains(fmt.Sprint(failure["error"]), "cannot be operated") {
		t.Fatalf("integrated plane %d: %v", code, failure)
	}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/compute/enable", "secret", nil); code != http.StatusNotFound {
		t.Fatalf("unknown plane: %d", code)
	}
	if code := call(t, server, http.MethodPost, "/v1/worker/planes/media/restart", "secret", nil); code != http.StatusNotFound {
		t.Fatalf("unknown operation: %d", code)
	}
	if code := call(t, server, http.MethodGet, "/v1/worker/planes/media/enable", "secret", nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET of an operation: %d", code)
	}
	planes.mu.Lock()
	calls := strings.Join(planes.calls, "; ")
	planes.mu.Unlock()
	want := "enable media; disable media; drain media timeout=0s wait=false bounded=false; drain media timeout=1m30s wait=true bounded=false; disable transfer; enable compute"
	if calls != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", calls, want)
	}

	if code := call(t, planesServer(t, nil), http.MethodGet, "/v1/worker/planes", "secret", nil); code != http.StatusNotImplemented {
		t.Fatalf("no operator: %d", code)
	}
}
