package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testHotkey = "orchestrator_hotkey_ss58"

func statusServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/orchestrators/"+testHotkey {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer orchestrator-key" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func loggedLines(apiURL, apiKey string) []string {
	var lines []string
	logHumanVerification(context.Background(), apiURL, testHotkey, apiKey, func(format string, values ...any) {
		lines = append(lines, fmt.Sprintf(format, values...))
	})
	return lines
}

func TestLogHumanVerificationLogsOneLine(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unverified", http.StatusOK, `{"id":"o","hotkey":"h","human_verification":{"status":"unverified","tier":null,"verified_at":null,"eligible_until":null}}`,
			"WARNING: human verification: unverified; emission weight is ×0.5 until a YanezYID is verified with beam-orchestrator human-verify"},
		{"verified", http.StatusOK, `{"human_verification":{"status":"verified","tier":"high","verified_at":"2026-12-01T10:00:00.000Z","eligible_until":"2099-03-01T10:00:00.000Z"}}`,
			"human verification: verified, eligible until "},
		{"not found", http.StatusNotFound, `{"error":"orchestrator not found"}`,
			"human verification: status not read: BeamCore answered orchestrator not found (HTTP 404)"},
		{"not JSON", http.StatusOK, `<html>`, "human verification: status not read: BeamCore answered with a response that is not JSON"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			lines := loggedLines(statusServer(t, test.status, test.body).URL+"/", "orchestrator-key")
			if len(lines) != 1 || !strings.HasPrefix(lines[0], test.want) {
				t.Fatalf("lines %q, want one starting %q", lines, test.want)
			}
		})
	}
}

func TestLogHumanVerificationStaysQuietWithoutAStatus(t *testing.T) {
	if lines := loggedLines(statusServer(t, http.StatusOK, `{"id":"o","hotkey":"h"}`).URL, "orchestrator-key"); len(lines) != 0 {
		t.Fatalf("no human_verification: lines %q", lines)
	}
	if lines := loggedLines("https://beamcore.example.com", ""); len(lines) != 0 {
		t.Fatalf("no API key: lines %q", lines)
	}
	if lines := loggedLines("", "orchestrator-key"); len(lines) != 1 || !strings.Contains(lines[0], "BEAM_PUBLIC_API_URL") {
		t.Fatalf("no URL: lines %q", lines)
	}
}

func TestHumanVerificationLine(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) string { return now.Add(offset).Format(time.RFC3339) }
	local := func(offset time.Duration) string { return now.Add(offset).Local().Format("2006-01-02 15:04 MST") }
	cases := []struct {
		name   string
		status humanVerification
		want   string
	}{
		{"verified", humanVerification{Status: "verified", EligibleUntil: at(90 * 24 * time.Hour)},
			"human verification: verified, eligible until " + local(90*24*time.Hour) + " (in 90 days)"},
		{"verified within 7 days", humanVerification{Status: "verified", EligibleUntil: at(3 * 24 * time.Hour)},
			"WARNING: human verification: verified, eligible until " + local(3*24*time.Hour) + " (in 3 days); verify the YanezYID again with beam-orchestrator human-verify to keep the full emission weight"},
		{"verified for hours", humanVerification{Status: "verified", EligibleUntil: at(5 * time.Hour)},
			"WARNING: human verification: verified, eligible until " + local(5*time.Hour) + " (in 5 hours); verify the YanezYID again with beam-orchestrator human-verify to keep the full emission weight"},
		{"expired", humanVerification{Status: "expired", EligibleUntil: at(-24 * time.Hour)},
			"WARNING: human verification: expired " + local(-24*time.Hour) + "; emission weight is ×0.5 until a YanezYID is verified with beam-orchestrator human-verify"},
		{"expired without a date", humanVerification{Status: "expired"},
			"WARNING: human verification: expired; emission weight is ×0.5 until a YanezYID is verified with beam-orchestrator human-verify"},
		{"unverified", humanVerification{Status: "unverified"},
			"WARNING: human verification: unverified; emission weight is ×0.5 until a YanezYID is verified with beam-orchestrator human-verify"},
		{"unknown", humanVerification{Status: "pending"}, `human verification: status "pending"`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := humanVerificationLine(test.status, now); got != test.want {
				t.Fatalf("line\n got %q\nwant %q", got, test.want)
			}
		})
	}
}
