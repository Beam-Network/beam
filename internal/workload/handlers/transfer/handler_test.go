package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestHandlerStreamsRangeToDestination(t *testing.T) {
	content := []byte("0123456789abcdef")
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Range") != "bytes=4-11" {
			t.Errorf("Range = %q", request.Header.Get("Range"))
		}
		response.Header().Set("Content-Range", "bytes 4-11/16")
		response.WriteHeader(http.StatusPartialContent)
		_, _ = response.Write(content[4:12])
	}))
	defer source.Close()

	var uploaded string
	destination := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		uploaded = string(body)
		response.Header().Set("ETag", `"etag-part-1"`)
		response.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()

	digest := sha256.Sum256(content[4:12])
	payload, _ := json.Marshal(contracts.MultipartTransfer{
		Parts: []contracts.TransferPart{{
			Index: 1, Offset: 4, Length: 8, SourceRange: true,
			Source:         contracts.HTTPEndpoint{URL: source.URL},
			Destination:    contracts.HTTPEndpoint{URL: destination.URL, Method: http.MethodPut},
			ExpectedSHA256: hex.EncodeToString(digest[:]),
		}},
	})
	handler := NewHandler(http.DefaultClient)
	spec := domain.Spec{Kind: domain.KindTransferMultipart, Payload: payload}
	if err := handler.Validate(spec); err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != "456789ab" {
		t.Fatalf("uploaded = %q", uploaded)
	}
	if result.BytesProcessed != 8 || result.Outputs["part.1.etag"] != "etag-part-1" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestHandlerResumesFromCompletedPartCheckpoint(t *testing.T) {
	content := []byte("abcdefgh")
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.WriteHeader(http.StatusPartialContent)
		if request.Header.Get("Range") == "bytes=0-3" {
			_, _ = response.Write(content[:4])
		} else {
			_, _ = response.Write(content[4:])
		}
	}))
	defer source.Close()
	var firstUploads atomic.Int64
	first := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		firstUploads.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		response.WriteHeader(http.StatusOK)
	}))
	defer first.Close()
	var secondUploads atomic.Int64
	second := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		attempt := secondUploads.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		if attempt == 1 {
			response.WriteHeader(http.StatusForbidden)
			return
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer second.Close()
	payload, _ := json.Marshal(contracts.MultipartTransfer{Parts: []contracts.TransferPart{
		{Index: 1, Offset: 0, Length: 4, SourceRange: true, Source: contracts.HTTPEndpoint{URL: source.URL}, Destination: contracts.HTTPEndpoint{URL: first.URL}},
		{Index: 2, Offset: 4, Length: 4, SourceRange: true, Source: contracts.HTTPEndpoint{URL: source.URL}, Destination: contracts.HTTPEndpoint{URL: second.URL}},
	}})
	spec := domain.Spec{WorkloadID: "work", AttemptID: "attempt", Kind: domain.KindTransferMultipart, Payload: payload}
	var durable *domain.Checkpoint
	persist := func(value domain.Checkpoint) error { copy := value; durable = &copy; return nil }
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	ctx := workloadcheckpoint.WithManager(context.Background(), initial, persist)
	if _, err := NewHandler(http.DefaultClient).Execute(ctx, spec); err == nil {
		t.Fatal("first execution unexpectedly succeeded")
	}
	if durable == nil || durable.Sequence != 1 {
		t.Fatalf("missing completed-part checkpoint: %+v", durable)
	}
	ctx = workloadcheckpoint.WithManager(context.Background(), durable, persist)
	result, err := NewHandler(http.DefaultClient).Execute(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.BytesProcessed != 8 || firstUploads.Load() != 1 || secondUploads.Load() != 2 {
		t.Fatalf("result=%+v first=%d second=%d", result, firstUploads.Load(), secondUploads.Load())
	}
}

func presignedSpec(sourceURL, destinationURL string) domain.Spec {
	payload, _ := json.Marshal(contracts.MultipartTransfer{Parts: []contracts.TransferPart{{
		Index: 1, Offset: 0, Length: 4, SourceRange: true,
		Source:      contracts.HTTPEndpoint{URL: sourceURL},
		Destination: contracts.HTTPEndpoint{URL: destinationURL, Method: http.MethodPut},
	}}})
	return domain.Spec{Kind: domain.KindTransferMultipart, Payload: payload}
}

func TestHandlerRetriesTransientPresignedAnswers(t *testing.T) {
	var gets, puts atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		if gets.Add(1) == 1 {
			http.Error(response, "ServiceUnavailable", http.StatusServiceUnavailable)
			return
		}
		response.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(response, "abcd")
	}))
	defer source.Close()
	destination := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		if puts.Add(1) == 1 {
			response.WriteHeader(http.StatusInternalServerError)
			return
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	handler := NewHandler(http.DefaultClient)
	var waits []time.Duration
	handler.wait = func(_ context.Context, delay time.Duration) error { waits = append(waits, delay); return nil }
	result, err := handler.Execute(context.Background(), presignedSpec(source.URL, destination.URL))
	if err != nil {
		t.Fatal(err)
	}
	if result.BytesProcessed != 4 || gets.Load() != 3 || puts.Load() != 2 ||
		len(waits) != 2 || waits[0] != uploadRetryBackoff || waits[1] != 2*uploadRetryBackoff {
		t.Fatalf("result=%+v gets=%d puts=%d waits=%v", result, gets.Load(), puts.Load(), waits)
	}
}

func TestHandlerStopsPresignedRetries(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		timeout time.Duration
		puts    int32
		err     string
	}{
		"attempts exhausted": {status: http.StatusInternalServerError, puts: presignedAttempts, err: "part 1: destination returned HTTP 500"},
		"refused":            {status: http.StatusForbidden, puts: 1, err: "part 1: destination returned HTTP 403"},
		"lease ends":         {status: http.StatusServiceUnavailable, timeout: 100 * time.Millisecond, puts: 1, err: "part 1: destination returned HTTP 503"},
	} {
		source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
			response.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(response, "abcd")
		}))
		var puts atomic.Int32
		destination := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			puts.Add(1)
			_, _ = io.Copy(io.Discard, request.Body)
			response.WriteHeader(test.status)
		}))
		ctx, cancel := context.WithCancel(context.Background())
		if test.timeout > 0 {
			ctx, cancel = context.WithTimeout(context.Background(), test.timeout)
		}
		handler := NewHandler(http.DefaultClient)
		handler.wait = func(context.Context, time.Duration) error { return nil }
		_, err := handler.Execute(ctx, presignedSpec(source.URL, destination.URL))
		cancel()
		source.Close()
		destination.Close()
		if err == nil || err.Error() != test.err || puts.Load() != test.puts {
			t.Errorf("%s: err=%v puts=%d", name, err, puts.Load())
		}
	}
}

func TestHandlerRejectsIgnoredRange(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(response, "complete-object")
	}))
	defer source.Close()
	destination := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	payload, _ := json.Marshal(contracts.MultipartTransfer{
		Parts: []contracts.TransferPart{{
			Index: 1, Length: 4, SourceRange: true,
			Source:      contracts.HTTPEndpoint{URL: source.URL},
			Destination: contracts.HTTPEndpoint{URL: destination.URL},
		}},
	})
	_, err := NewHandler(http.DefaultClient).Execute(context.Background(), domain.Spec{Payload: payload})
	if err == nil || !strings.Contains(err.Error(), "ignored required byte range") {
		t.Fatalf("error = %v", err)
	}
}

func TestDefaultHandlerRefusesInternalSource(t *testing.T) {
	var sourceHits, destinationHits atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		sourceHits.Add(1)
		_, _ = io.WriteString(response, "internal")
	}))
	defer source.Close()
	destination := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		destinationHits.Add(1)
		response.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	payload, _ := json.Marshal(contracts.MultipartTransfer{Parts: []contracts.TransferPart{{
		Index: 1, Length: 8,
		Source:      contracts.HTTPEndpoint{URL: source.URL},
		Destination: contracts.HTTPEndpoint{URL: destination.URL, Method: http.MethodPut},
	}}})
	if _, err := NewHandler(nil).Execute(context.Background(), domain.Spec{Kind: domain.KindTransferMultipart, Payload: payload}); err == nil {
		t.Fatal("default handler fetched a loopback source")
	}
	if sourceHits.Load() != 0 || destinationHits.Load() != 0 {
		t.Fatalf("source hits = %d, destination hits = %d", sourceHits.Load(), destinationHits.Load())
	}
}
