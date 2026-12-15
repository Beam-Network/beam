package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const humanVerifyControlToken = "control-secret"

var printedCode = regexp.MustCompile(`(?m)^  Code:    ([0-9a-f]{16}) ([0-9a-f]{16})$`)

type humanVerifyRequest struct {
	raw    string
	fields map[string]any
}

func humanVerifyServer(t *testing.T, status int, body string, received *humanVerifyRequest) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/workers/human-verification" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "worker-key" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		if received != nil {
			received.raw = string(raw)
			if err := json.Unmarshal(raw, &received.fields); err != nil {
				t.Errorf("request body %q: %v", raw, err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func workerControlAPI(t *testing.T) string {
	t.Helper()
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	workerServer, err := server.New(identity, nil, engine, governor, store, humanVerifyControlToken)
	if err != nil {
		t.Fatal(err)
	}
	control := httptest.NewServer(workerServer.Handler())
	t.Cleanup(control.Close)
	return strings.TrimPrefix(control.URL, "http://")
}

func humanVerifyAt(t *testing.T, beamCore *httptest.Server, address, token string, arguments ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	arguments = append(arguments, "--beamcore-public-api-url", beamCore.URL+"/", "--api-key", "worker-key",
		"--addr", address, "--control-token", token, "--state", filepath.Join(t.TempDir(), "workloads.json"))
	code := humanVerifyCommand(arguments, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func humanVerifyCLI(t *testing.T, beamCore *httptest.Server, arguments ...string) (int, string, string) {
	t.Helper()
	return humanVerifyAt(t, beamCore, workerControlAPI(t), humanVerifyControlToken, arguments...)
}

func requireCodeHash(t *testing.T, stdout string, received humanVerifyRequest) string {
	t.Helper()
	match := printedCode.FindStringSubmatch(stdout)
	if match == nil {
		t.Fatalf("stdout %q has no Code line", stdout)
	}
	code := match[1] + match[2]
	sum := sha256.Sum256([]byte(code))
	if received.fields["code_hash"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("code_hash %v is not the SHA-256 of the printed code %s", received.fields["code_hash"], code)
	}
	if strings.Contains(received.raw, code) || strings.Contains(received.raw, match[1]) || strings.Contains(received.raw, match[2]) {
		t.Fatalf("request body %q carries the code", received.raw)
	}
	return code
}

func humanVerifyReplyJSON(kind, push string, expiresAt time.Time) string {
	reply := map[string]any{
		"request_id": "8f0e7f53-4a8e-4b38-9d4f-1f1f0c5f2b10",
		"kind":       kind,
		"verify_url": "https://verify.example.com/v/abc",
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
		"push":       nil,
	}
	if push != "" {
		reply["push"] = push
	}
	encoded, _ := json.Marshal(reply)
	return string(encoded)
}

func TestHumanVerifyPrintsTheLinkForTheBoundPerson(t *testing.T) {
	var received humanVerifyRequest
	expiresAt := time.Now().Add(15*time.Minute + 20*time.Second)
	server := humanVerifyServer(t, http.StatusCreated, humanVerifyReplyJSON("reverify", "sent", expiresAt), &received)
	code, stdout, stderr := humanVerifyCLI(t, server)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	requireCodeHash(t, stdout, received)
	if len(received.fields) != 1 {
		t.Fatalf("request body = %v, want only code_hash", received.fields)
	}
	for _, want := range []string{
		"  Link:    https://verify.example.com/v/abc\n  Code:    ",
		"  Expires: " + expiresAt.Local().Format("2006-01-02 15:04 MST") + " (in 15 minutes)\n",
		"Enter the code on the verify page from this worker's network.\n",
		"person bound to this worker",
		"A notification was sent to the bound person's phone.\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout %q lacks %q", stdout, want)
		}
	}
}

func TestHumanVerifyNewPersonEnrolls(t *testing.T) {
	var received humanVerifyRequest
	reply := humanVerifyReplyJSON("enroll", "", time.Now().Add(10*time.Minute))
	server := humanVerifyServer(t, http.StatusCreated, reply, &received)
	code, stdout, stderr := humanVerifyCLI(t, server, "--new-person")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	requireCodeHash(t, stdout, received)
	if received.fields["kind"] != "enroll" || len(received.fields) != 2 {
		t.Fatalf("request body = %v, want kind enroll and code_hash", received.fields)
	}
	if !strings.Contains(stdout, "person who operates this worker") || strings.Contains(stdout, "notification") {
		t.Fatalf("stdout %q", stdout)
	}

	code, stdout, stderr = humanVerifyCLI(t, server, "--json")
	if code != 0 {
		t.Fatalf("--json: exit %d, stderr %q", code, stderr)
	}
	var printed, answered map[string]any
	if err := json.Unmarshal([]byte(stdout), &printed); err != nil {
		t.Fatalf("--json: stdout %q: %v", stdout, err)
	}
	_ = json.Unmarshal([]byte(reply), &answered)
	jsonCode, _ := printed["code"].(string)
	sum := sha256.Sum256([]byte(jsonCode))
	if received.fields["code_hash"] != hex.EncodeToString(sum[:]) || strings.Contains(received.raw, jsonCode) {
		t.Fatalf("--json: code %q does not match the code_hash sent in %q", jsonCode, received.raw)
	}
	delete(printed, "code")
	if encodedPrinted, encodedAnswer := mustJSON(t, printed), mustJSON(t, answered); encodedPrinted != encodedAnswer {
		t.Fatalf("--json: printed %s, BeamCore answered %s", encodedPrinted, encodedAnswer)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestHumanVerifyMapsFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"rate limited", http.StatusTooManyRequests, `{"error":"rate_limited","retry_after_seconds":42}`, "try again in 42 seconds."},
		{"unavailable", http.StatusServiceUnavailable, `{"error":"human_verification_unavailable"}`, "Human verification is unavailable on BeamCore right now"},
		{"bad key", http.StatusUnauthorized, `{"error":"unauthorized"}`, "BeamCore rejected the API key"},
		{"not a worker key", http.StatusForbidden, `{"error":"worker_key_required"}`, "This API key is not a worker key"},
		{"unregistered worker", http.StatusNotFound, `{"error":"worker_not_found"}`, "no registered worker for this API key"},
		{"invalid reply", http.StatusCreated, `{"kind":"enroll"}`, "without a valid verify_url and expires_at"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			server := humanVerifyServer(t, test.status, test.body, nil)
			code, stdout, stderr := humanVerifyCLI(t, server)
			if code != 1 || stdout != "" || !strings.Contains(stderr, test.want) || strings.Count(stderr, "\n") != 1 {
				t.Fatalf("exit %d, stdout %q, stderr %q, want %q", code, stdout, stderr, test.want)
			}
		})
	}
}

func TestHumanVerifyNeedsTheURLAndKey(t *testing.T) {
	t.Setenv("BEAM_PUBLIC_API_URL", "")
	t.Setenv("BEAM_WORKER_API_KEY", "")
	var stdout, stderr bytes.Buffer
	if code := humanVerifyCommand(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "BEAM_PUBLIC_API_URL") {
		t.Fatalf("no URL: exit %d, stderr %q", code, stderr.String())
	}
	stderr.Reset()
	t.Setenv("BEAM_PUBLIC_API_URL", "https://beamcore.example.com")
	if code := humanVerifyCommand(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "BEAM_WORKER_API_KEY") {
		t.Fatalf("no key: exit %d, stderr %q", code, stderr.String())
	}
}

func TestHumanVerifyNeedsTheRunningWorker(t *testing.T) {
	beamCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("BeamCore was asked: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(beamCore.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stopped := listener.Addr().String()
	_ = listener.Close()
	running := workerControlAPI(t)

	cases := []struct {
		name, address, token, want string
	}{
		{"unreachable", stopped, humanVerifyControlToken, "could not reach the running worker's control API at " + stopped + ": start the worker"},
		{"wrong token", running, "wrong", "the running worker rejected the control token"},
		{"no token", running, "", "found no control token for the running worker"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			code, stdout, stderr := humanVerifyAt(t, beamCore, test.address, test.token)
			if code != 1 || stdout != "" || !strings.Contains(stderr, test.want) || strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, ".\n") {
				t.Fatalf("exit %d, stdout %q, stderr %q, want %q", code, stdout, stderr, test.want)
			}
		})
	}
}
