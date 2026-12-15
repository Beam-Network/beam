package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func humanVerifyServer(t *testing.T, status int, body string, received *map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/orchestrators/human-verification" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer orchestrator-key" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		if received != nil {
			if err := json.Unmarshal(raw, received); err != nil {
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

func humanVerifyCLI(server *httptest.Server, arguments ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	arguments = append(arguments, "--beamcore-public-api-url", server.URL+"/", "--api-key", "orchestrator-key")
	code := humanVerifyCommand(arguments, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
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
	var received map[string]any
	expiresAt := time.Now().Add(15*time.Minute + 20*time.Second)
	server := humanVerifyServer(t, http.StatusCreated, humanVerifyReplyJSON("reverify", "sent", expiresAt), &received)
	code, stdout, stderr := humanVerifyCLI(server)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if len(received) != 0 {
		t.Fatalf("request body = %v, want {}", received)
	}
	for _, want := range []string{
		"  Link:    https://verify.example.com/v/abc\n",
		"  Expires: " + expiresAt.Local().Format("2006-01-02 15:04 MST") + " (in 15 minutes)\n",
		"person bound to this orchestrator",
		"A notification was sent to the bound person's phone.\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout %q lacks %q", stdout, want)
		}
	}
}

func TestHumanVerifyNewPersonEnrolls(t *testing.T) {
	var received map[string]any
	reply := humanVerifyReplyJSON("enroll", "", time.Now().Add(10*time.Minute))
	server := humanVerifyServer(t, http.StatusCreated, reply, &received)
	code, stdout, stderr := humanVerifyCLI(server, "--new-person")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if received["kind"] != "enroll" || len(received) != 1 {
		t.Fatalf("request body = %v, want {\"kind\":\"enroll\"}", received)
	}
	if !strings.Contains(stdout, "person who operates this orchestrator") || strings.Contains(stdout, "notification") {
		t.Fatalf("stdout %q", stdout)
	}

	code, stdout, stderr = humanVerifyCLI(server, "--json")
	if code != 0 || stdout != reply+"\n" {
		t.Fatalf("--json: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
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
		{"not an orchestrator key", http.StatusForbidden, `{"error":"orchestrator_key_required"}`, "This API key is not an orchestrator key"},
		{"unregistered orchestrator", http.StatusNotFound, `{"error":"orchestrator_not_found"}`, "no registered orchestrator for this API key"},
		{"invalid reply", http.StatusCreated, `{"kind":"enroll"}`, "without a valid verify_url and expires_at"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			server := humanVerifyServer(t, test.status, test.body, nil)
			code, stdout, stderr := humanVerifyCLI(server)
			if code != 1 || stdout != "" || !strings.Contains(stderr, test.want) || strings.Count(stderr, "\n") != 1 {
				t.Fatalf("exit %d, stdout %q, stderr %q, want %q", code, stdout, stderr, test.want)
			}
		})
	}
}

func TestHumanVerifyRateLimitFallsBackToRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate_limited"}`)
	}))
	t.Cleanup(server.Close)
	code, _, stderr := humanVerifyCLI(server)
	if code != 1 || !strings.Contains(stderr, "try again in 5 minutes.") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

func TestHumanVerifyNeedsTheURLAndKey(t *testing.T) {
	t.Setenv("BEAM_PUBLIC_API_URL", "")
	t.Setenv("BEAMCORE_NATS_PASSWORD", "")
	var stdout, stderr bytes.Buffer
	if code := humanVerifyCommand(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "BEAM_PUBLIC_API_URL") {
		t.Fatalf("no URL: exit %d, stderr %q", code, stderr.String())
	}
	stderr.Reset()
	t.Setenv("BEAM_PUBLIC_API_URL", "https://beamcore.example.com")
	if code := humanVerifyCommand(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "BEAMCORE_NATS_PASSWORD") {
		t.Fatalf("no key: exit %d, stderr %q", code, stderr.String())
	}
}
