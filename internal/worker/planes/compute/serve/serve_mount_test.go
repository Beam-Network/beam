package serve

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestServeMountForwardsTheBodyWhileTheAnswerStreams(t *testing.T) {
	scratch := computetest.ShortScratch(t)
	mounts, err := NewServeMounts(scratch, computetest.NewDirectServer(t))
	if err != nil {
		t.Fatal(err)
	}
	directory := runseat.ServeSocketDirectory(scratch)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(directory, "duplex.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	head := []byte(`{"serviceId":"msvc_unitduplex01",`)
	tail := []byte(`"requestId":"mreq_unitduplex000000000001"}`)

	seat := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		controller := http.NewResponseController(response)
		_ = controller.EnableFullDuplex()
		start := make([]byte, len(head))
		if _, err := io.ReadFull(request.Body, start); err != nil {
			WriteServeError(response, http.StatusBadRequest, "serve_input_invalid", err.Error())
			return
		}
		response.Header().Set("Content-Type", "application/x-ndjson")
		response.WriteHeader(http.StatusOK)
		_ = controller.Flush()
		rest, err := io.ReadAll(request.Body)
		if err != nil {
			return
		}
		line, _ := json.Marshal(map[string]any{"type": "result", "result": map[string]any{"body": string(start) + string(rest)}})
		_, _ = response.Write(append(line, '\n'))
	})}
	go func() { _ = seat.Serve(listener) }()
	t.Cleanup(func() { _ = seat.Close() })

	ticket := "ticket-serve-mount-duplex"
	digest := sha256.Sum256([]byte(ticket))
	const seatID, attemptID = "seat_mount_duplex", "attempt_mount_duplex"
	reply, err := mounts.MountServe(context.Background(), runseat.ServeMount{SeatID: seatID, AttemptID: attemptID, Socket: socket,
		TicketSHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounts.UnmountServe(context.Background(), seatID, attemptID) })
	client := computetest.ServeMediaClient{BaseURL: reply.BaseURL, Fingerprint: reply.TLSCertificateSHA256, SeatID: seatID, Ticket: ticket}

	body, send := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, client.URL("/ops/serve.call"), body)
	request.ContentLength = int64(len(head) + len(tail))
	request.Header.Set("Authorization", "Bearer "+ticket)
	request.Header.Set("Content-Type", "application/json")
	go func() { _, _ = send.Write(head) }()

	go func() {
		<-ctx.Done()
		_ = send.CloseWithError(ctx.Err())
	}()
	response, err := client.HTTPClient().Do(request)
	if err != nil {
		t.Fatalf("the answer did not begin while the request body was on its way: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status %d", response.StatusCode)
	}
	if _, err := send.Write(tail); err != nil {
		t.Fatal(err)
	}
	_ = send.Close()
	line, err := bufio.NewReader(response.Body).ReadBytes('\n')
	if err != nil {
		t.Fatalf("the answer broke off: %v", err)
	}
	var answer struct {
		Type   string `json:"type"`
		Result struct {
			Body string `json:"body"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &answer); err != nil || answer.Type != "result" || answer.Result.Body != string(head)+string(tail) {
		t.Fatalf("answer %q", line)
	}
}
