//go:build unix

package seat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	grantRepo     = "acme-labs/secret-model"
	grantRevision = "4c8e1f2a3b5d6e7f8091a2b3c4d5e6f708192a3b"

	grantA = "bhg_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	grantB = "bhg_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type grantHub struct {
	mu        sync.Mutex
	accepted  map[string]bool
	failing   bool
	weights   []byte
	bearers   []string
	probes    atomic.Int64
	downloads atomic.Int64
}

func (hub *grantHub) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	hub.mu.Lock()
	bearer := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
	hub.bearers = append(hub.bearers, bearer)
	accepted, failing := hub.accepted[bearer], hub.failing
	hub.mu.Unlock()
	switch {
	case request.URL.Path != "/"+grantRepo+"/resolve/"+grantRevision+"/model.bin":
		http.NotFound(response, request)
		return
	case failing:
		http.Error(response, "unavailable", http.StatusServiceUnavailable)
		return
	case !accepted:
		response.Header().Set("X-Error-Code", "GatedRepo")
		http.Error(response, "serve_grant_invalid", http.StatusUnauthorized)
		return
	}
	if request.Header.Get("Range") == "bytes=0-0" {
		hub.probes.Add(1)
	} else {
		hub.downloads.Add(1)
	}
	http.ServeContent(response, request, "model.bin", time.Time{}, bytes.NewReader(hub.weights))
}

func (hub *grantHub) set(accepted map[string]bool, failing bool) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.accepted, hub.failing = accepted, failing
}

func grantSeat(t *testing.T, f *serveTestSeat, server *httptest.Server, weights []byte) {
	t.Helper()
	sum := sha256.Sum256(weights)
	serve := f.serve.serve
	serve.HubAccess = runcontrol.ServeHubAccessGrant
	serve.HubOrigins = []string{server.URL}
	serve.Model = runcontrol.ServedModel{Source: "beam-hub", Endpoint: server.URL, Repo: grantRepo, Revision: grantRevision, Format: "weights",
		Files: []runcontrol.ServedModelFile{{Path: "model.bin", SizeBytes: int64(len(weights)), SHA256: hex.EncodeToString(sum[:])}}}
	f.serve.serve = serve
	f.host.seat.Serve = &serve
}

func siblingSeat(t *testing.T, f *serveTestSeat, attemptID string) *seatServe {
	t.Helper()
	seat := f.host.seat
	seat.SeatID, seat.AttemptID = "seat_"+attemptID, attemptID
	serve := *seat.Serve
	seat.Serve = &serve
	scratch := f.host.actions.Config.ScratchRoot
	host := &seatHost{actions: &computehost.Handler{Config: f.host.actions.Config}, spec: f.host.spec, seat: seat,
		directory: runseat.SeatDirectory(scratch, attemptID), workspace: runseat.WorkspaceDirectory(scratch, attemptID),
		inbox: runseat.InboxDirectory(scratch, attemptID), done: make(chan struct{})}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	s := &seatServe{host: host, serve: serve, mounter: &recordingMounts{}}
	t.Cleanup(s.close)
	return s
}

func startGranted(t *testing.T, s *seatServe, server *httptest.Server) {
	t.Helper()
	if failure := s.start(context.Background()); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	s.manager.HuggingFace().Client = server.Client()
}

func errorLine(answer string) *modelserve.Error {
	for _, line := range strings.Split(strings.TrimSpace(answer), "\n") {
		var typed struct {
			Type  string            `json:"type"`
			Error *modelserve.Error `json:"error"`
		}
		if json.Unmarshal([]byte(line), &typed) == nil && typed.Error != nil && (typed.Type == "error" || typed.Type == "") {
			return typed.Error
		}
	}
	return nil
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(writer) })
	return &output
}

func TestGrantSeatPreparesItsModelOnServeStartWithTheGrant(t *testing.T) {
	output := captureLog(t)
	weights := []byte("private weights")
	hub := &grantHub{accepted: map[string]bool{grantA: true}, weights: weights}
	server := httptest.NewTLSServer(hub)
	t.Cleanup(server.Close)
	f := newServeTestSeat(t, nil, false)
	grantSeat(t, f, server, weights)
	startGranted(t, f.serve, server)
	if f.mounts.count() != 1 || f.event(runseat.EventRuntime) == nil {
		t.Fatalf("the seat's endpoint: %d mounts", f.mounts.count())
	}
	hub.mu.Lock()
	requests := len(hub.bearers)
	hub.mu.Unlock()
	models := filepath.Join(f.host.actions.Config.ScratchRoot, "serve-models", "beam-hub")
	if _, err := os.Stat(models); requests != 0 || !os.IsNotExist(err) {
		t.Fatalf("the seat prepared its model before serve.start: %d Hub requests, %v", requests, err)
	}

	const serviceID = "msvc_grant000001"
	start := func(grant any) string {
		payload := map[string]any{"serviceId": serviceID, "predict": json.RawMessage(serveTestPredict)}
		if grant != nil {
			payload["hubGrant"] = grant
		}
		return f.serveOperation(t, f.serve, modelserve.OperationStart, payload)
	}
	for name, grant := range map[string]any{"no grant": nil, "an empty grant": "", "a grant with a space": "bhg_ a"} {
		if coded := errorLine(start(grant)); coded == nil || coded.Code != modelserve.CodeInputInvalid {
			t.Fatalf("serve.start with %s answered %+v", name, coded)
		}
	}
	answer := start(grantA)
	if !strings.Contains(answer, `"type":"result"`) || !strings.Contains(answer, `"phase":"download"`) {
		t.Fatalf("serve.start with the grant answered %s", answer)
	}
	hub.mu.Lock()
	bearers := append([]string(nil), hub.bearers...)
	hub.mu.Unlock()
	if hub.probes.Load() != 1 || hub.downloads.Load() != 1 {
		t.Fatalf("Hub: %d probes, %d downloads", hub.probes.Load(), hub.downloads.Load())
	}
	for _, bearer := range bearers {
		if bearer != grantA {
			t.Fatalf("the Hub was sent %q, not the start's grant", bearer)
		}
	}
	if _, err := os.Stat(filepath.Join(f.host.directory, serveServiceFile)); !os.IsNotExist(err) {
		t.Fatalf("a granted service is recorded: %v", err)
	}
	for _, secret := range []string{grantRepo, "acme-labs--secret-model", grantRevision, grantA} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("a log line holds %q:\n%s", secret, output.String())
		}
	}
	if !strings.Contains(output.String(), runseat.PrivateModelName(f.serve.serve.Model)) {
		t.Fatalf("the seat never names its private model:\n%s", output.String())
	}

	public := newServeTestSeat(t, nil, false)
	if failure := public.serve.start(context.Background()); failure != nil {
		t.Fatalf("public seat start: %v", failure)
	}
	answer = public.serveOperation(t, public.serve, modelserve.OperationStart,
		map[string]any{"serviceId": "msvc_public00001", "predict": json.RawMessage(serveTestPredict), "hubGrant": grantA})
	if coded := errorLine(answer); coded == nil || coded.Code != modelserve.CodeInputInvalid {
		t.Fatalf("an anonymous seat's start with a grant answered %s", answer)
	}
}

func TestGrantSeatOfAnotherDeploymentGetsNothingFromAWarmFolder(t *testing.T) {
	weights := []byte("private weights")
	hub := &grantHub{accepted: map[string]bool{grantA: true}, weights: weights}
	server := httptest.NewTLSServer(hub)
	t.Cleanup(server.Close)
	f := newServeTestSeat(t, nil, false)
	grantSeat(t, f, server, weights)
	startGranted(t, f.serve, server)
	answer := f.serveOperation(t, f.serve, modelserve.OperationStart,
		map[string]any{"serviceId": "msvc_granta00001", "predict": json.RawMessage(serveTestPredict), "hubGrant": grantA})
	if !strings.Contains(answer, `"type":"result"`) || hub.downloads.Load() != 1 {
		t.Fatalf("the first seat: %s (%d downloads)", answer, hub.downloads.Load())
	}

	other := siblingSeat(t, f, "att_grant_other")
	startGranted(t, other, server)
	answer = f.serveOperation(t, other, modelserve.OperationStart,
		map[string]any{"serviceId": "msvc_grantb00001", "predict": json.RawMessage(serveTestPredict), "hubGrant": grantB})
	if coded := errorLine(answer); coded == nil || coded.Code != modelserve.CodeHFGated || coded.Retryable {
		t.Fatalf("another deployment's grant answered %s", answer)
	}
	if _, err := os.Stat(filepath.Join(other.host.directory, seatModelsRecord)); !os.IsNotExist(err) || hub.downloads.Load() != 1 {
		t.Fatalf("the refused seat holds a model folder (%v), %d downloads", err, hub.downloads.Load())
	}

	hub.set(map[string]bool{grantA: true}, true)
	failing := siblingSeat(t, f, "att_grant_failing")
	startGranted(t, failing, server)
	answer = f.serveOperation(t, failing, modelserve.OperationStart,
		map[string]any{"serviceId": "msvc_grantf00001", "predict": json.RawMessage(serveTestPredict), "hubGrant": grantA})
	if coded := errorLine(answer); coded == nil || coded.Code != modelserve.CodeHFDownloadFailed || !coded.Retryable {
		t.Fatalf("a failing Hub answered %s", answer)
	}

	hub.set(map[string]bool{grantA: true}, false)
	probes := hub.probes.Load()
	authorized := siblingSeat(t, f, "att_grant_authorized")
	startGranted(t, authorized, server)
	answer = f.serveOperation(t, authorized, modelserve.OperationStart,
		map[string]any{"serviceId": "msvc_grantc00001", "predict": json.RawMessage(serveTestPredict), "hubGrant": grantA})
	if !strings.Contains(answer, `"type":"result"`) || hub.downloads.Load() != 1 || hub.probes.Load() != probes+1 {
		t.Fatalf("an authorized seat: %s (%d downloads, %d probes)", answer, hub.downloads.Load(), hub.probes.Load()-probes)
	}
}

func TestGrantSeatHostStartedAgainResumesNoService(t *testing.T) {
	weights := []byte("private weights")
	hub := &grantHub{accepted: map[string]bool{grantA: true}, weights: weights}
	server := httptest.NewTLSServer(hub)
	t.Cleanup(server.Close)
	f := newServeTestSeat(t, nil, false)
	grantSeat(t, f, server, weights)
	startGranted(t, f.serve, server)
	const serviceID = "msvc_grantr00001"
	answer := f.serveOperation(t, f.serve, modelserve.OperationStart,
		map[string]any{"serviceId": serviceID, "predict": json.RawMessage(serveTestPredict), "hubGrant": grantA})
	if !strings.Contains(answer, `"type":"result"`) {
		t.Fatalf("serve.start answered %s", answer)
	}
	f.serve.kill()
	f.host.releaseModels(false)
	record, _ := json.Marshal(servedService{ServiceID: serviceID, Predict: json.RawMessage(serveTestPredict)})
	if err := os.WriteFile(filepath.Join(f.host.directory, serveServiceFile), record, 0o600); err != nil {
		t.Fatal(err)
	}

	engine, commands := engineLog(t, f.host.actions.Config.OCIBinary)
	mounts := &recordingMounts{}
	host, s := f.resumed(t, engine, mounts)
	if failure := s.start(context.Background()); failure != nil {
		t.Fatalf("resumed seat start: %v", failure)
	}
	if mounts.count() != 1 {
		t.Fatalf("the resumed seat's endpoint: %d mounts", mounts.count())
	}
	if state, _ := serviceState(s.manager.Status(serviceID), serviceID); state == "ready" || state == "starting" {
		t.Fatalf("the resumed seat started its granted service on its own: %s", state)
	}
	for _, command := range commands() {
		if strings.HasPrefix(command, "run ") {
			t.Fatalf("the resumed seat ran a container: %v", commands())
		}
	}
	if loads := findLoads(host.directory); len(loads) != 0 {
		t.Fatalf("the resumed seat's program loaded: %v", loads)
	}
}
