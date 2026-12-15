package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

var presenceCodePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func presenceServer(t *testing.T, now time.Time) (*Server, *httptest.Server) {
	t.Helper()
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	workerServer, err := New(identity, nil, engine, governor, store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	workerServer.presence.now = func() time.Time { return now }
	server := httptest.NewServer(workerServer.Handler())
	t.Cleanup(server.Close)
	return workerServer, server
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

func sameCode(a, b HumanVerificationCode) bool {
	return a.Code == b.Code && a.CodeHash == b.CodeHash && a.ExpiresAt.Equal(b.ExpiresAt)
}

func TestHumanVerificationCodeRequiresTheControlToken(t *testing.T) {
	workerServer, server := presenceServer(t, time.Now())
	for _, token := range []string{"", "wrong"} {
		if status := call(t, server, http.MethodPost, "/v1/human-verification/code", token, nil); status != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d, want 401", token, status)
		}
	}
	if workerServer.presence.current.Code != "" {
		t.Fatalf("an unauthorized request drew a code")
	}
	if status := call(t, server, http.MethodGet, "/v1/human-verification/code", "secret", nil); status != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d, want 405", status)
	}
}

func TestHumanVerificationCodeIsHeldForItsLifetime(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	workerServer, server := presenceServer(t, now)
	var reply HumanVerificationCode
	if status := call(t, server, http.MethodPost, "/v1/human-verification/code", "secret", &reply); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if !presenceCodePattern.MatchString(reply.Code) {
		t.Fatalf("code %q is not 32 lowercase hex characters", reply.Code)
	}
	sum := sha256.Sum256([]byte(reply.Code))
	if reply.CodeHash != hex.EncodeToString(sum[:]) || HumanVerificationCodeHash(reply.Code) != reply.CodeHash {
		t.Fatalf("code_hash %q is not the SHA-256 of %q", reply.CodeHash, reply.Code)
	}
	if want := now.Add(15 * time.Minute); !reply.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at %s, want %s", reply.ExpiresAt, want)
	}
	if held := workerServer.presence.current; !sameCode(held, reply) {
		t.Fatalf("held %+v, answered %+v", held, reply)
	}
}

func TestHumanVerificationCodeReplacesThePreviousCode(t *testing.T) {
	workerServer, server := presenceServer(t, time.Now())
	var first, second HumanVerificationCode
	call(t, server, http.MethodPost, "/v1/human-verification/code", "secret", &first)
	call(t, server, http.MethodPost, "/v1/human-verification/code", "secret", &second)
	if first.Code == second.Code || first.CodeHash == second.CodeHash {
		t.Fatalf("second code %q repeats the first", second.Code)
	}
	if held := workerServer.presence.current; !sameCode(held, second) {
		t.Fatalf("held %+v, want the second code %+v", held, second)
	}
}
