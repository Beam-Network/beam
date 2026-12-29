package seat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func newBareServeSeat(t *testing.T) (*seatServe, computetest.ServeMediaClient) {
	t.Helper()
	scratch := computetest.ShortScratch(t)
	mounts, err := serve.NewServeMounts(scratch, computetest.NewDirectServer(t))
	if err != nil {
		t.Fatal(err)
	}
	ticket := "ticket-serve-media-unit"
	digest := sha256.Sum256([]byte(ticket))
	host := &seatHost{seat: runseat.Seat{SeatID: "seat_media_unit", AttemptID: "attempt_media_unit"}, directory: scratch, done: make(chan struct{})}
	s := &seatServe{host: host, mounter: mounts, ticket: digest[:], expires: time.Now().Add(time.Hour),
		manager: modelserve.New(modelserve.Options{StateDirectory: filepath.Join(scratch, "serve")})}
	directory := runseat.ServeSocketDirectory(scratch)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	s.socket = filepath.Join(directory, "unit.sock")
	listener, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(listener) }()
	reply, err := mounts.MountServe(context.Background(), runseat.ServeMount{SeatID: host.seat.SeatID, AttemptID: host.seat.AttemptID,
		Socket: s.socket, TicketSHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	s.mounted = true
	t.Cleanup(s.close)
	return s, computetest.ServeMediaClient{BaseURL: reply.BaseURL, Fingerprint: reply.TLSCertificateSHA256, SeatID: host.seat.SeatID, Ticket: ticket}
}

func relayLink(t *testing.T, conn io.ReadWriteCloser, handle func(modelserve.MediaLinkRecord)) *modelserve.MediaLink {
	t.Helper()
	link := modelserve.NewMediaLink(conn, modelserve.MediaLinkOptions{Side: modelserve.MediaLinkRelay, Handle: handle})
	t.Cleanup(link.Close)
	if err := link.Send(modelserve.MediaLinkRecord{Type: modelserve.MediaRecordCodec, MimeType: modelserve.CodecVP8}); err != nil {
		t.Fatal(err)
	}
	return link
}

func awaitPeerEnd(t *testing.T, link *modelserve.MediaLink, within time.Duration) string {
	t.Helper()
	select {
	case <-link.Done():
	case <-time.After(within):
		t.Fatalf("the stream did not end within %s", within)
	}
	end, ok := link.PeerEnd()
	if !ok {
		closedBy, _ := link.ClosedLocally()
		t.Logf("no end record: failure %v, closed locally %q", link.Failure(), closedBy)
		return ""
	}
	return end.Reason
}

func readServeError(t *testing.T, response *http.Response) string {
	t.Helper()
	defer response.Body.Close()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(response.Body).Decode(&body)
	return body.Error.Code
}

func mediaAttachPayload(serviceID, attachmentID string) map[string]any {
	return map[string]any{"serviceId": serviceID, "attachmentId": attachmentID, "operation": "detect-live",
		"source": map[string]any{"roomId": "btr_room_unit", "channelId": "camera", "streamId": "flow-1"},
		"result": map[string]any{"channelId": "camera-detect-live"}}
}

func TestServeMediaStreamThroughMount(t *testing.T) {
	s, client := newBareServeSeat(t)
	s.mediaWait = 2 * time.Second
	s.serviceID = "msvc_unitmedia01"

	if response, _ := client.OpenStream(t, "mmed_unitstream01", "", true); response.StatusCode != http.StatusUnauthorized ||
		readServeError(t, response) != modelserve.CodeForbidden {
		t.Fatalf("no ticket: %d", response.StatusCode)
	}
	if response, _ := client.OpenStream(t, "mmed_unitstream01", "not-the-ticket", true); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong ticket: %d", response.StatusCode)
	}

	if response, _ := client.OpenStream(t, "mmed_unitstream01", client.Ticket, false); response.StatusCode != http.StatusUpgradeRequired ||
		readServeError(t, response) != modelserve.CodeInputInvalid {
		t.Fatalf("no upgrade: %d", response.StatusCode)
	}
	if response, _ := client.OpenStream(t, "not-an-attachment", client.Ticket, true); response.StatusCode != http.StatusNotFound {
		t.Fatalf("bad attachment id: %d", response.StatusCode)
	}

	t.Run("stream-then-attach", func(t *testing.T) {
		response, conn := client.OpenStream(t, "mmed_unitstream01", client.Ticket, true)
		if conn == nil || !strings.EqualFold(response.Header.Get("Upgrade"), modelserve.MediaLinkUpgrade) {
			t.Fatalf("upgrade answered %d %v", response.StatusCode, response.Header)
		}
		link := relayLink(t, conn, nil)
		media, _ := client.Status(t)["media"].(map[string]any)
		if media["protocol"] != serveMediaProtocol || media["attachmentId"] != "mmed_unitstream01" {
			t.Fatalf("status media %v", media)
		}
		if response, _ := client.OpenStream(t, "mmed_unitstream02", client.Ticket, true); response.StatusCode != http.StatusConflict ||
			readServeError(t, response) != modelserve.CodeBusy {
			t.Fatalf("second stream: %d", response.StatusCode)
		}
		if busy := client.Op(t, modelserve.OperationMediaAttach, mediaAttachPayload(s.serviceID, "mmed_unitstream02")); busy.Status != http.StatusConflict {
			t.Fatalf("second attach: %d %v", busy.Status, busy.Wait(t, 5*time.Second))
		}

		attach := client.Op(t, modelserve.OperationMediaAttach, mediaAttachPayload(s.serviceID, "mmed_unitstream01"))
		last := attach.Wait(t, 10*time.Second)
		if attach.Status != http.StatusOK || last["type"] != "error" || last["error"].(map[string]any)["code"] != modelserve.CodeNotFound {
			t.Fatalf("attach: %d %v", attach.Status, last)
		}
		if reason := awaitPeerEnd(t, link, 5*time.Second); reason != modelserve.MediaLinkError {
			t.Fatalf("stream end %q", reason)
		}
		if media, _ := client.Status(t)["media"].(map[string]any); media["attachmentId"] != nil {
			t.Fatalf("the slot was kept: %v", media)
		}
	})

	t.Run("attach-then-stream", func(t *testing.T) {
		attach := client.Op(t, modelserve.OperationMediaAttach, mediaAttachPayload(s.serviceID, "mmed_unitstream03"))
		time.Sleep(200 * time.Millisecond)
		_, conn := client.OpenStream(t, "mmed_unitstream03", client.Ticket, true)
		if conn == nil {
			t.Fatal("no upgrade")
		}
		link := relayLink(t, conn, nil)
		if last := attach.Wait(t, 10*time.Second); last["type"] != "error" || last["error"].(map[string]any)["code"] != modelserve.CodeNotFound {
			t.Fatalf("attach: %v", last)
		}
		if reason := awaitPeerEnd(t, link, 5*time.Second); reason != modelserve.MediaLinkError {
			t.Fatalf("stream end %q", reason)
		}
	})

	t.Run("attach-without-stream", func(t *testing.T) {
		attach := client.Op(t, modelserve.OperationMediaAttach, mediaAttachPayload(s.serviceID, "mmed_unitstream04"))
		last := attach.Wait(t, 10*time.Second)
		if last["type"] != "error" || last["error"].(map[string]any)["code"] != modelserve.CodeMediaUnavailable {
			t.Fatalf("attach: %v", last)
		}
	})

	t.Run("stream-unclaimed", func(t *testing.T) {
		_, conn := client.OpenStream(t, "mmed_unitstream05", client.Ticket, true)
		if conn == nil {
			t.Fatal("no upgrade")
		}
		link := relayLink(t, conn, nil)
		if reason := awaitPeerEnd(t, link, 10*time.Second); reason != modelserve.MediaLinkError {
			t.Fatalf("stream end %q", reason)
		}
	})

	t.Run("seat-stops", func(t *testing.T) {
		_, conn := client.OpenStream(t, "mmed_unitstream06", client.Ticket, true)
		if conn == nil {
			t.Fatal("no upgrade")
		}
		link := relayLink(t, conn, nil)
		s.close()
		if reason := awaitPeerEnd(t, link, 10*time.Second); reason != modelserve.MediaLinkSessionStopped {
			t.Fatalf("stream end %q", reason)
		}
	})
}
