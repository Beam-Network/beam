package wcp

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"
)

func TestSessionEndedResetsBackoffAfterHandshake(t *testing.T) {
	client := &Client{config: ClientConfig{Address: "orchestrator:7443"}}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	now := time.Now()

	if client.sessionEnded(false, errors.New("dial refused"), now) {
		t.Fatal("a failed dial reset the backoff")
	}
	if client.sessionEnded(false, errors.New("dial refused"), now.Add(time.Second)) {
		t.Fatal("a second failed dial reset the backoff")
	}
	if client.failedAttempts != 2 {
		t.Fatalf("failedAttempts = %d, want 2", client.failedAttempts)
	}
	if !client.sessionEnded(true, errors.New("connection reset"), now.Add(2*time.Second)) {
		t.Fatal("a session that completed the handshake kept the long backoff")
	}
	if client.failedAttempts != 0 {
		t.Fatalf("failedAttempts = %d after an established session", client.failedAttempts)
	}
	if !client.sessionEnded(false, nil, now.Add(3*time.Second)) {
		t.Fatal("a clean close kept the long backoff")
	}
	if logged := strings.Count(output.String(), "ended:"); logged != 1 {
		t.Fatalf("logged %d session errors within one minute, want 1", logged)
	}
	client.sessionEnded(false, errors.New("dial refused"), now.Add(2*sessionLogInterval))
	if logged := strings.Count(output.String(), "ended:"); logged != 2 {
		t.Fatalf("logged %d session errors after the interval, want 2", logged)
	}
}
