package roomtransfer

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestStorageFailureClassIsBoundedAndNeverCarriesTheURL(t *testing.T) {
	signed := "https://bucket.example/object?X-Amz-Signature=secret"
	for _, test := range []struct {
		err   error
		class string
	}{
		{storageFault("route_expired", "storage assignment is expired or outside its range"), "route_expired"},
		{httpFault("", 503, "storage destination returned HTTP 503"), "http_503"},
		{httpFault("route_", 403, "storage route control rejected assignment: HTTP 403"), "route_http_403"},
		{transportFault("transport", "storage destination write failed", timeoutError{}), "transport_timeout"},
		{transportFault("transport", "storage destination write failed", &net.OpError{Op: "dial", Err: errors.New("refused " + signed)}), "transport_dial"},
		{transportFault("source_transport", "storage source read failed", context.DeadlineExceeded), "source_transport_timeout"},
		{transportFault("transport", "storage destination write failed", errors.New("unexpected " + signed)), "transport_other"},
		{context.Canceled, "cancelled"},
		{errors.New("unclassified " + signed), "other"},
	} {
		if got := storageFailureClass(test.err); got != test.class {
			t.Fatalf("storageFailureClass(%q) = %q, want %q", test.err, got, test.class)
		}
		if strings.Contains(test.err.Error(), "X-Amz-Signature") && test.class != "other" {
			t.Fatalf("classified storage error message leaked its URL: %q", test.err)
		}
	}
}

func TestStorageRedirectIsClassifiedThroughTheTransportError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
	}))
	defer server.Close()
	client := storageHTTPClient()
	client.Transport = server.Client().Transport
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/part?X-Amz-Signature=secret", nil)
	_, err := client.Do(request)
	failure := transportFault("transport", "storage destination write failed", err)
	if got := storageFailureClass(failure); got != "transport_redirect" {
		t.Fatalf("redirect class = %q, want transport_redirect", got)
	}
	if strings.Contains(failure.Error(), "X-Amz-Signature") {
		t.Fatalf("storage error leaked the request URL: %q", failure)
	}
}

func TestStorageSourceBodyReadFailureIsClassifiedByItsCause(t *testing.T) {
	const length = 64
	payload := bytes.Repeat([]byte{'x'}, length)
	partial := func(w http.ResponseWriter, declared string) {
		w.Header().Set("Content-Range", "bytes 0-63/64")
		if declared != "" {
			w.Header().Set("Content-Length", declared)
		}
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
	}
	for _, test := range []struct {
		name  string
		serve func(http.ResponseWriter, *http.Request)
		class string
	}{
		{"stalled body", func(w http.ResponseWriter, r *http.Request) {
			partial(w, "64")
			_, _ = w.Write(payload[:8])
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, "source_body_timeout"},
		{"dropped connection", func(w http.ResponseWriter, r *http.Request) {
			partial(w, "64")
			_, _ = w.Write(payload[:8])
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, "source_body_reset"},
		{"declared length differs", func(w http.ResponseWriter, r *http.Request) {
			partial(w, "32")
			_, _ = w.Write(payload[:32])
		}, "source_length_mismatch"},
		{"body exceeds range", func(w http.ResponseWriter, r *http.Request) {
			partial(w, "")
			_, _ = w.Write(append(payload, 'x'))
		}, "source_length_mismatch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(test.serve))
			defer server.Close()
			client := storageHTTPClient()
			client.Transport = server.Client().Transport
			client.Timeout = 300 * time.Millisecond
			transfer := contracts.RoomTransfer{FileSizeBytes: length, SourceLease: contracts.TunnelLease{LeaseID: "source",
				Role: contracts.TunnelLeaseRoleSourceRead, Storage: &contracts.StorageLease{MemberID: "source", SizeBytes: length}}}
			route := contracts.StorageRoute{Length: length,
				Endpoint: contracts.HTTPEndpoint{URL: server.URL + "/object?X-Amz-Signature=secret", Method: http.MethodGet}}
			_, _, err := readStorageRoute(context.Background(), client, transfer, route, 0, time.Now)
			if got := storageFailureClass(err); got != test.class {
				t.Fatalf("storageFailureClass(%v) = %q, want %q", err, got, test.class)
			}
			if strings.Contains(err.Error(), "X-Amz-Signature") {
				t.Fatalf("storage error leaked the request URL: %q", err)
			}
		})
	}
}
