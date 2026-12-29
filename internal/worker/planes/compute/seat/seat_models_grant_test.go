package seat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	gatedRepo     = "acme-labs/gated-base"
	gatedRevision = "5d9e2f3a4b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e"
	gatedToken    = "bhg_gggggggggggggggggggggggggggggggggggggggggg"
)

type gatedHub struct {
	server  *httptest.Server
	weights []byte
	mu      sync.Mutex
	bearers []string
}

func newGatedHub(t *testing.T) *gatedHub {
	hub := &gatedHub{weights: []byte("gated weights")}
	hub.server = httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		bearer := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		hub.mu.Lock()
		hub.bearers = append(hub.bearers, bearer)
		hub.mu.Unlock()
		switch {
		case request.URL.Path != "/"+gatedRepo+"/resolve/"+gatedRevision+"/model.bin":
			http.NotFound(response, request)
		case bearer != gatedToken:
			response.Header().Set("X-Error-Code", "GatedRepo")
			http.Error(response, "grant_invalid", http.StatusUnauthorized)
		default:
			http.ServeContent(response, request, "model.bin", time.Time{}, bytes.NewReader(hub.weights))
		}
	}))
	t.Cleanup(hub.server.Close)
	return hub
}

func gatedSeat(t *testing.T, hub *gatedHub, attempt string) *seatHost {
	t.Helper()
	sum := sha256.Sum256(hub.weights)
	model := runcontrol.BoundModel{Source: "beam-hub", Endpoint: hub.server.URL, Repo: gatedRepo, Revision: gatedRevision, Format: "weights",
		Files:     []runcontrol.ServedModelFile{{Path: "model.bin", SizeBytes: int64(len(hub.weights)), SHA256: hex.EncodeToString(sum[:])}},
		HubAccess: runcontrol.ModelHubAccessGrant}
	scratch := t.TempDir()
	seat := runseat.Seat{RunID: "drun_grant", SeatID: "seat_" + attempt, AttemptID: attempt, Lifetime: "task",
		ModelHubOrigins: []string{hub.server.URL},
		Slots: []runseat.SlotAction{{Slot: "train", Package: "@beam/trainer", Version: "1.0.0",
			Sandbox: contracts.ActionSandbox{Runtime: computehost.SandboxOCI, OCIImage: "registry.example/trainer@sha256:" + strings.Repeat("b", 64)},
			Models:  map[string]runcontrol.BoundModel{"baseModel": model}}}}
	host := &seatHost{actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: scratch}}, seat: seat,
		directory: runseat.SeatDirectory(scratch, attempt), workspace: runseat.WorkspaceDirectory(scratch, attempt),
		inbox: runseat.InboxDirectory(scratch, attempt), modelClient: hub.server.Client(), done: make(chan struct{}),
		spec: domain.Spec{Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: 1 << 30}}}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.releaseModels(true) })
	return host
}

func grantRequest(t *testing.T, host *seatHost) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		host.mu.Lock()
		for _, event := range host.state.Events {
			if event.Kind == runseat.EventModelsGrant && event.ModelsGrant != nil {
				host.mu.Unlock()
				return event.ModelsGrant.PublicKey
			}
		}
		host.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no models_grant event")
	return ""
}

func signal(t *testing.T, host *seatHost, sequence int64, message runseat.Message) {
	t.Helper()
	encoded, err := json.Marshal(runseat.Signal{RunID: host.seat.RunID, SeatID: host.seat.SeatID, AttemptID: host.seat.AttemptID,
		Sequence: sequence, Message: &message})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host.inbox, runseat.InboxMessageName(sequence)), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fetchAsync(host *seatHost) chan *seatFailure {
	done := make(chan *seatFailure, 1)
	go func() { done <- host.fetchModels(context.Background()) }()
	return done
}

func TestSeatReadsAGrantModelWithItsAttemptsRunGrant(t *testing.T) {
	hub := newGatedHub(t)
	host := gatedSeat(t, hub, "att_grant_1")
	done := fetchAsync(host)
	publicKey := grantRequest(t, host)
	attempt := runcontrol.RunGrantAttempt{RunID: host.seat.RunID, SeatID: host.seat.SeatID, AttemptID: host.seat.AttemptID}
	sealed, err := runcontrol.SealRunGrant(gatedToken, publicKey, attempt, nil)
	if err != nil {
		t.Fatal(err)
	}
	stale := strings.Repeat("A", 43) + "="
	signal(t, host, 1, runseat.Message{Type: runseat.MessageModelsGrant, ModelsGrant: &runseat.ModelsGrantAnswer{PublicKey: stale, Sealed: sealed}})
	signal(t, host, 2, runseat.Message{Type: runseat.MessageModelsGrant, ModelsGrant: &runseat.ModelsGrantAnswer{PublicKey: publicKey,
		Sealed: sealed, ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}})
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatalf("fetchModels: %v", failure)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("fetchModels did not end")
	}
	data, err := os.ReadFile(filepath.Join(host.models["train"]["baseModel"], "model.bin"))
	if err != nil || string(data) != "gated weights" {
		t.Fatalf("model.bin: %q %v", data, err)
	}
	hub.mu.Lock()
	for _, bearer := range hub.bearers {
		if bearer != gatedToken {
			t.Errorf("the Hub was sent %q", bearer)
		}
	}
	hub.mu.Unlock()
	state, _ := os.ReadFile(filepath.Join(host.directory, "host.json"))
	if bytes.Contains(state, []byte(gatedToken)) || !bytes.Contains(state, []byte(publicKey)) {
		t.Fatalf("the seat state holds the grant, or not the request: %s", state)
	}
	if host.state.Handled != 0 {
		t.Fatalf("the grant wait handled signals: %d", host.state.Handled)
	}
	for _, sequence := range []int64{1, 2} {
		if _, err := os.Stat(filepath.Join(host.inbox, runseat.InboxMessageName(sequence))); err != nil {
			t.Fatalf("signal %d left the inbox: %v", sequence, err)
		}
	}
}

func TestSeatFailsWithoutItsRunGrant(t *testing.T) {
	hub := newGatedHub(t)
	refused := func(code, detail string) runseat.Message {
		return runseat.Message{Type: runseat.MessageModelsGrant, ModelsGrant: &runseat.ModelsGrantAnswer{
			Refusal: &runcontrol.Failure{Code: code, Detail: &detail}}}
	}
	for _, test := range []struct {
		name      string
		answer    func(publicKey string) runseat.Message
		retryable bool
		detail    string
	}{
		{"revoked", func(key string) runseat.Message {
			m := refused(runcontrol.AckGrantRefused, "access_revoked")
			m.ModelsGrant.PublicKey = key
			return m
		}, false, "access_revoked"},
		{"unavailable", func(key string) runseat.Message {
			m := refused(runcontrol.AckGrantUnavailable, "the Beam Hub did not answer")
			m.ModelsGrant.PublicKey = key
			return m
		}, true, "grant_unavailable"},
		{"other attempt", func(key string) runseat.Message {
			sealed, err := runcontrol.SealRunGrant(gatedToken, key, runcontrol.RunGrantAttempt{RunID: "drun_grant", SeatID: "seat_other", AttemptID: "att_other"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return runseat.Message{Type: runseat.MessageModelsGrant, ModelsGrant: &runseat.ModelsGrantAnswer{PublicKey: key, Sealed: sealed}}
		}, false, "does not open"},
		{"stopped", func(string) runseat.Message {
			return runseat.Message{Type: runseat.MessageSeatStop, SeatStop: &runcontrol.SeatStop{}}
		}, false, "stopped"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := gatedSeat(t, hub, "att_"+strings.ReplaceAll(test.name, " ", "_"))
			done := fetchAsync(host)
			signal(t, host, 1, test.answer(grantRequest(t, host)))
			var failure *seatFailure
			select {
			case failure = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("fetchModels did not end")
			}
			if failure == nil || failure.code != "model_unavailable" || failure.retryable != test.retryable ||
				!strings.Contains(failure.detail, test.detail) {
				t.Fatalf("failure %+v", failure)
			}
			if _, err := os.Stat(filepath.Join(host.directory, "models", "train", "baseModel", "model.bin")); err == nil {
				t.Fatal("the model was laid out without a grant")
			}
		})
	}
}
