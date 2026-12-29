package roomtransfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type fakeRouteBusy struct {
	mu     sync.Mutex
	clock  time.Time
	sleeps []time.Duration
	jitter float64
}

func installFakeRouteBusy(t *testing.T) *fakeRouteBusy {
	t.Helper()
	fake := &fakeRouteBusy{clock: time.Unix(1_700_000_000, 0), jitter: 0.5}
	saved := routeBusy
	routeBusy = routeBusyPolicy{budget: routeBusyBudget, requestCap: routeBusyRequestCap,
		now: func() time.Time { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.clock },
		sleep: func(ctx context.Context, delay time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			fake.clock = fake.clock.Add(delay)
			fake.sleeps = append(fake.sleeps, delay)
			return nil
		},
		jitter: func() float64 { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.jitter }}
	t.Cleanup(func() { routeBusy = saved })
	return fake
}

func (fake *fakeRouteBusy) slept() []time.Duration {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return append([]time.Duration(nil), fake.sleeps...)
}

func routeServer(t *testing.T, now time.Time, reply func(n int64, w http.ResponseWriter) bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if reply != nil && reply(n, w) {
			return
		}
		_ = json.NewEncoder(w).Encode(contracts.StorageRoute{ChunkIndex: 0, Offset: 0, Length: 64, ExpiresAt: now.Add(time.Minute),
			Endpoint: contracts.HTTPEndpoint{URL: server.URL + "/object", Method: http.MethodGet}})
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func busyReply(w http.ResponseWriter, retryAfterMs int64, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	body := map[string]any{"error": routeBusyCode}
	if retryAfterMs > 0 {
		body["retryAfterMs"] = retryAfterMs
	}
	_ = json.NewEncoder(w).Encode(body)
}

func resolveSourceRoute(ctx context.Context, server *httptest.Server, now time.Time) (contracts.StorageRoute, error) {
	lease := contracts.TunnelLease{LeaseID: "source", IntentID: "source", Role: contracts.TunnelLeaseRoleSourceRead,
		Protocol: contracts.RoomStorageCapability, ExpiresAt: now.Add(10 * time.Minute),
		Storage:   &contracts.StorageLease{MemberID: "source", ResourceID: "source", SizeBytes: 64, ETag: `"frozen"`},
		Endpoints: []contracts.TunnelLeaseEndpoint{{URL: server.URL + "/route", Method: http.MethodPost, Headers: map[string]string{"X-Beam-Path-Token": "scoped-token"}}}}
	transfer := contracts.RoomTransfer{SchemaVersion: contracts.RoomStorageSchemaVersion, TransferID: "publication", LaneID: "lane",
		Attempt: 1, FileSizeBytes: 64, ChunkSizeBytes: 64, ChunkCount: 1, ChunkStart: 0, ChunkEnd: 0, SourceLease: lease}
	return resolveStorageRoute(ctx, server.Client(), transfer, "worker-1", lease, 0, "", now, &routeWait{})
}

func TestBusyRouteRefusalIsRetriedAfterItsHint(t *testing.T) {
	for _, test := range []struct {
		name         string
		retryAfterMs int64
		retryAfter   string
		want         time.Duration
	}{
		{"body hint wins over the header", 1200, "2", 1200 * time.Millisecond},
		{"header hint when the body has none", 0, "2", 2 * time.Second},
		{"hint below the contract is clamped up", 10, "", routeBusyHintMin},
		{"hint above the contract is clamped down", 60_000, "", routeBusyHintMax},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := installFakeRouteBusy(t)
			now := time.Now().UTC()
			server, requests := routeServer(t, now, func(n int64, w http.ResponseWriter) bool {
				if n == 1 {
					busyReply(w, test.retryAfterMs, test.retryAfter)
					return true
				}
				return false
			})
			route, err := resolveSourceRoute(context.Background(), server, now)
			if err != nil {
				t.Fatalf("busy then granted route failed: %v", err)
			}
			if route.Length != 64 || requests.Load() != 2 {
				t.Fatalf("route=%+v requests=%d, want the granted route after one retry", route, requests.Load())
			}
			if slept := fake.slept(); len(slept) != 1 || slept[0] != test.want {
				t.Fatalf("waits=%v, want [%v]", slept, test.want)
			}
		})
	}
}

func TestBusyRouteJitterStaysWithinAQuarterOfTheHint(t *testing.T) {
	fake := installFakeRouteBusy(t)
	for _, test := range []struct {
		jitter float64
		want   time.Duration
	}{{0, 750 * time.Millisecond}, {0.5, time.Second}, {0.999999, 1250 * time.Millisecond}} {
		fake.jitter = test.jitter
		delay, ok := (&routeWait{}).next(time.Second)
		if !ok || delay < test.want-time.Millisecond || delay > test.want {
			t.Fatalf("jitter %v: delay=%v ok=%v, want about %v", test.jitter, delay, ok, test.want)
		}
	}
}

func TestBusyRouteFailsWithRouteHTTP503OnceItsBudgetIsSpent(t *testing.T) {
	fake := installFakeRouteBusy(t)
	now := time.Now().UTC()
	server, requests := routeServer(t, now, func(_ int64, w http.ResponseWriter) bool {
		busyReply(w, 1000, "1")
		return true
	})
	_, err := resolveSourceRoute(context.Background(), server, now)
	if got := storageFailureClass(err); got != "route_http_503" {
		t.Fatalf("class=%q (%v), want route_http_503", got, err)
	}
	var total time.Duration
	for _, delay := range fake.slept() {
		total += delay
	}

	if total > routeBusyBudget || len(fake.slept()) != 5 || requests.Load() != 6 {
		t.Fatalf("waited %v in %d waits over %d requests, want 5 waits within %v", total, len(fake.slept()), requests.Load(), routeBusyBudget)
	}
	if strings.Contains(err.Error(), server.URL) || strings.Contains(err.Error(), "scoped-token") {
		t.Fatalf("busy failure leaked the route control: %q", err)
	}
}

func TestBusyRouteWaitStopsOnContextCancellation(t *testing.T) {

	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server, requests := routeServer(t, now, func(_ int64, w http.ResponseWriter) bool {
		busyReply(w, 4000, "4")
		time.AfterFunc(50*time.Millisecond, cancel)
		return true
	})
	started := time.Now()
	_, err := resolveSourceRoute(ctx, server, now)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("cancellation took %v", elapsed)
	}
	if !errors.Is(err, context.Canceled) || storageFailureCode(err) != "cancelled" || requests.Load() != 1 {
		t.Fatalf("err=%v code=%q requests=%d, want a cancelled route after one request", err, storageFailureCode(err), requests.Load())
	}
}

func TestNonBusyRouteRefusalsStillFailAtOnce(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		class  string
	}{
		{"503 with another error code", http.StatusServiceUnavailable, `{"error":"room_storage_route_unavailable","retryAfterMs":500}`, "route_http_503"},
		{"503 without a JSON body", http.StatusServiceUnavailable, "service unavailable", "route_http_503"},
		{"503 with an oversized body", http.StatusServiceUnavailable, `{"error":"room_storage_route_busy","pad":"` + strings.Repeat("x", 8<<10) + `"}`, "route_http_503"},
		{"429 carrying the busy code", http.StatusTooManyRequests, `{"error":"room_storage_route_busy"}`, "route_http_429"},
		{"403", http.StatusForbidden, `{"error":"forbidden"}`, "route_http_403"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := installFakeRouteBusy(t)
			now := time.Now().UTC()
			server, requests := routeServer(t, now, func(_ int64, w http.ResponseWriter) bool {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
				return true
			})
			_, err := resolveSourceRoute(context.Background(), server, now)
			if got := storageFailureClass(err); got != test.class || requests.Load() != 1 || len(fake.slept()) != 0 {
				t.Fatalf("class=%q requests=%d waits=%v, want %s at once", got, requests.Load(), fake.slept(), test.class)
			}
		})
	}
}

func TestBusyRouteWithoutAHintBacksOff(t *testing.T) {
	fake := installFakeRouteBusy(t)
	now := time.Now().UTC()
	server, requests := routeServer(t, now, func(n int64, w http.ResponseWriter) bool {
		if n <= 3 {
			busyReply(w, 0, "")
			return true
		}
		return false
	})
	if _, err := resolveSourceRoute(context.Background(), server, now); err != nil {
		t.Fatalf("busy then granted route failed: %v", err)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if slept := fake.slept(); requests.Load() != 4 || len(slept) != len(want) || slept[0] != want[0] || slept[1] != want[1] || slept[2] != want[2] {
		t.Fatalf("waits=%v over %d requests, want %v", slept, requests.Load(), want)
	}

	fake = installFakeRouteBusy(t)
	server, requests = routeServer(t, now, func(_ int64, w http.ResponseWriter) bool {
		busyReply(w, 0, "")
		return true
	})
	_, err := resolveSourceRoute(context.Background(), server, now)
	if got := storageFailureClass(err); got != "route_http_503" || requests.Load() != 5 || len(fake.slept()) != 4 || fake.slept()[3] != 1500*time.Millisecond {
		t.Fatalf("class=%q waits=%v requests=%d, want route_http_503 after the capped backoff", got, fake.slept(), requests.Load())
	}
}

func TestBusyRouteBudgetCoversEveryWriteRetryOfTheChunk(t *testing.T) {

	fake := installFakeRouteBusy(t)
	now := time.Now().UTC()
	payload := []byte("chunk payload")
	var routes, puts atomic.Int64
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/part" {
			puts.Add(1)
			http.Error(w, "retryable", http.StatusServiceUnavailable)
			return
		}
		if routes.Add(1)%2 == 1 {
			busyReply(w, 3000, "")
			return
		}
		var request contracts.StorageRouteRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		_ = json.NewEncoder(w).Encode(contracts.StorageRoute{ChunkIndex: 0, Length: int64(len(payload)), ExpiresAt: now.Add(time.Minute),
			PartNumber: 1, UploadID: "upload", Endpoint: contracts.HTTPEndpoint{URL: server.URL + "/part", Method: http.MethodPut,
				Headers: map[string]string{"Content-MD5": request.ContentMD5}}})
	}))
	defer server.Close()
	lease := contracts.TunnelLease{LeaseID: "bucket", IntentID: "bucket", Role: contracts.TunnelLeaseRoleTargetWrite, TargetMemberID: "bucket",
		Protocol: contracts.RoomStorageCapability, ExpiresAt: now.Add(10 * time.Minute),
		Storage:   &contracts.StorageLease{MemberID: "bucket", ResourceID: "bucket", SizeBytes: int64(len(payload))},
		Endpoints: []contracts.TunnelLeaseEndpoint{{URL: server.URL + "/route", Method: http.MethodPost}}}
	transfer := contracts.RoomTransfer{SchemaVersion: contracts.RoomStorageSchemaVersion, TransferID: "publication", LaneID: "lane", Attempt: 1,
		FileSizeBytes: int64(len(payload)), ChunkSizeBytes: int64(len(payload)), ChunkCount: 1, ChunkStart: 0, ChunkEnd: 0}
	target := contracts.RoomTransferDestination{MemberID: "bucket", Lease: lease}
	_, err := writeStorageChunk(context.Background(), server.Client(), transfer, "worker-1", target, 0, payload, "sha", "md5",
		func() time.Time { return now }, routeWait{})

	if got := storageFailureClass(err); got != "route_http_503" || fmt.Sprint(fake.slept()) != "[3s 2s]" || puts.Load() != 2 {
		t.Fatalf("class=%q waits=%v puts=%d, want route_http_503 after 3 s + 2 s shared by the chunk", got, fake.slept(), puts.Load())
	}
}

func TestBusySourceAndTargetRoutesShareOneChunkBudget(t *testing.T) {
	for _, test := range []struct {
		name       string
		targetBusy int
		targetHint int64
		wantWaits  []time.Duration
		wantClass  string
	}{
		{"target refused past the chunk budget", -1, 2000, []time.Duration{2 * time.Second, 2 * time.Second, time.Second}, "route_http_503"},
		{"target granted within the chunk budget", 1, 500, []time.Duration{2 * time.Second, 2 * time.Second, 500 * time.Millisecond}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := installFakeRouteBusy(t)
			now := time.Now().UTC()
			content := bytes.Repeat([]byte("x"), 4096)
			var sourceRoutes, targetRoutes atomic.Int64
			var baseURL string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/routes/source", "/routes/bucket":
					var request contracts.StorageRouteRequest
					_ = json.NewDecoder(r.Body).Decode(&request)
					if r.URL.Path == "/routes/source" {
						if sourceRoutes.Add(1) <= 2 {
							busyReply(w, 2000, "2")
							return
						}
						_ = json.NewEncoder(w).Encode(contracts.StorageRoute{ChunkIndex: 0, Length: int64(len(content)), ExpiresAt: now.Add(5 * time.Minute),
							Endpoint: contracts.HTTPEndpoint{URL: baseURL + "/source", Method: http.MethodGet}})
						return
					}
					if n := targetRoutes.Add(1); test.targetBusy < 0 || n <= int64(test.targetBusy) {
						busyReply(w, test.targetHint, "")
						return
					}
					_ = json.NewEncoder(w).Encode(contracts.StorageRoute{ChunkIndex: 0, Length: int64(len(content)), ExpiresAt: now.Add(5 * time.Minute),
						PartNumber: 1, UploadID: "upload", Endpoint: contracts.HTTPEndpoint{URL: baseURL + "/part", Method: http.MethodPut,
							Headers: map[string]string{"Content-MD5": request.ContentMD5}}})
				case "/source":
					w.Header().Set("ETag", `"frozen"`)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(content)-1, len(content)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(content)
				case "/part":
					body, _ := io.ReadAll(r.Body)
					digest := md5.Sum(body)
					if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
						http.Error(w, "checksum", http.StatusBadRequest)
						return
					}
					w.Header().Set("ETag", `"part"`)
				}
			}))
			defer server.Close()
			baseURL = server.URL
			lease := func(member, role string) contracts.TunnelLease {
				return contracts.TunnelLease{LeaseID: member, IntentID: member, Role: role, Protocol: contracts.RoomStorageCapability,
					ExpiresAt: now.Add(10 * time.Minute), Storage: &contracts.StorageLease{MemberID: member, ResourceID: member, SizeBytes: int64(len(content)), ETag: `"frozen"`},
					Endpoints: []contracts.TunnelLeaseEndpoint{{URL: baseURL + "/routes/" + member, Method: http.MethodPost,
						Headers: map[string]string{"X-Beam-Path-Token": "scoped-token"}}}}
			}
			targetLease := lease("bucket", contracts.TunnelLeaseRoleTargetWrite)
			targetLease.TargetMemberID = "bucket"
			transfer := contracts.RoomTransfer{SchemaVersion: contracts.RoomStorageSchemaVersion, BatchID: "batch", RoomID: "room", ChannelID: "channel",
				PublicationID: "publication", TransferID: "publication", SnapshotVersion: 1, LaneID: "lane", Attempt: 1,
				Protection: contracts.RoomTransferProtection{Scheme: contracts.RoomStorageProtectionScheme}, FileSizeBytes: int64(len(content)),
				ChunkSizeBytes: int64(len(content)), ChunkCount: 1, ChunkStart: 0, ChunkEnd: 0, SourceLease: lease("source", contracts.TunnelLeaseRoleSourceRead),
				Targets: []contracts.RoomTransferDestination{{MemberID: "bucket", Lease: targetLease}}}
			handler := NewHandler(Config{StorageListenAddress: "127.0.0.1:0", StorageAdvertiseURL: "https://127.0.0.1:{port}"})
			handler.storageClient = server.Client()
			t.Cleanup(func() {
				if handler.storageServer != nil {
					_ = handler.storageServer.http.Close()
				}
			})
			payload, _ := json.Marshal(transfer)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := handler.Execute(ctx, domain.Spec{Payload: payload, Identity: domain.Identity{WorkerID: "worker-1"}, Resources: domain.Resources{MemoryBytes: 96 << 20}})
			if err != nil {
				t.Fatal(err)
			}
			var total time.Duration
			for _, delay := range fake.slept() {
				total += delay
			}
			if total > routeBusyBudget || fmt.Sprint(fake.slept()) != fmt.Sprint(test.wantWaits) {
				t.Fatalf("waits=%v (total %v), want %v within the %v chunk budget", fake.slept(), total, test.wantWaits, routeBusyBudget)
			}
			failures := result.Outputs["room_failures"]
			if test.wantClass == "" && (failures != "null" || result.Outputs["missing"] != "[]") {
				t.Fatalf("unexpected failure: %v", result.Outputs)
			}
			if test.wantClass != "" && (!strings.Contains(failures, `"detail":"`+test.wantClass+`"`) || !strings.Contains(failures, `"origin":"storage_provider"`)) {
				t.Fatalf("room_failures=%s, want a storage_provider failure with detail %s", failures, test.wantClass)
			}
		})
	}
}

func TestBusyRouteLastWaitIsCutToTheRemainingBudget(t *testing.T) {

	fake := installFakeRouteBusy(t)
	now := time.Now().UTC()
	server, requests := routeServer(t, now, func(n int64, w http.ResponseWriter) bool {
		switch n {
		case 1:
			busyReply(w, 2000, "")
			return true
		case 2:
			busyReply(w, 4000, "")
			return true
		}
		return false
	})
	if _, err := resolveSourceRoute(context.Background(), server, now); err != nil {
		t.Fatalf("route granted at the end of the budget failed: %v", err)
	}
	if fmt.Sprint(fake.slept()) != "[2s 3s]" || requests.Load() != 3 {
		t.Fatalf("waits=%v requests=%d, want [2s 3s] over 3 requests", fake.slept(), requests.Load())
	}
}

func TestRouteRequestAfterABusyRefusalEndsAtTheChunkCap(t *testing.T) {

	fake := installFakeRouteBusy(t)
	routeBusy.requestCap = 550 * time.Millisecond
	now := time.Now().UTC()
	var requests atomic.Int64
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			busyReply(w, 250, "")
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			http.Error(w, "late", http.StatusGatewayTimeout)
		}
	}))
	defer server.Close()
	defer close(release)
	started := time.Now()
	_, err := resolveSourceRoute(context.Background(), server, now)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("capped request took %v", elapsed)
	}
	if got := storageFailureClass(err); got != "route_transport_timeout" || requests.Load() != 2 || fmt.Sprint(fake.slept()) != "[250ms]" {
		t.Fatalf("class=%q requests=%d waits=%v, want route_transport_timeout at the cap", got, requests.Load(), fake.slept())
	}
}

func TestRouteRequestWithoutABusyRefusalIsNotCapped(t *testing.T) {

	installFakeRouteBusy(t)
	routeBusy.requestCap = 50 * time.Millisecond
	now := time.Now().UTC()
	server, _ := routeServer(t, now, func(_ int64, _ http.ResponseWriter) bool {
		time.Sleep(300 * time.Millisecond)
		return false
	})
	if _, err := resolveSourceRoute(context.Background(), server, now); err != nil {
		t.Fatalf("slow grant without a busy refusal failed: %v", err)
	}
}
