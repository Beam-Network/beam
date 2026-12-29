package roomtransfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/storagehttp"
)

const storageIdleConnectionsPerHost = 256

func storageHTTPClient() *http.Client {
	client := storagehttp.NewClient(35 * time.Second)
	transport := client.Transport.(*http.Transport)
	transport.MaxIdleConns = 0
	transport.MaxIdleConnsPerHost = storageIdleConnectionsPerHost
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return storageFault("redirect", "storage redirects are not permitted")
	}
	return client
}

type storageError struct {
	class   string
	message string
	cause   error
}

func (e *storageError) Error() string { return e.message }
func (e *storageError) Unwrap() error { return e.cause }

func storageFault(class, message string) error {
	return &storageError{class: class, message: message}
}

func transportFault(prefix, message string, cause error) error {
	return &storageError{class: prefix + "_" + transportClass(cause), message: message, cause: cause}
}

func transportClass(err error) string {
	var inner *storageError
	var netErr net.Error
	var opErr *net.OpError
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	switch {
	case errors.As(err, &inner):
		return inner.class
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.As(err, &certErr), errors.As(err, &recordErr):
		return "tls"
	case errors.As(err, &opErr) && opErr.Op == "dial":
		return "dial"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "reset"
	}
	return "other"
}

func httpFault(prefix string, status int, message string) error {
	return storageFault(prefix+"http_"+strconv.Itoa(status), message)
}

func storageFailureClass(err error) string {
	var failure *storageError
	if errors.As(err, &failure) {
		return failure.class
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return "other"
}

func httpsEndpoint(endpoint contracts.HTTPEndpoint, method string) error {
	parsed, err := url.Parse(endpoint.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || endpoint.Method != method {
		return errors.New("invalid storage HTTPS endpoint")
	}
	return nil
}

const (
	routeBusyCode = "room_storage_route_busy"

	routeBusyBudget = 5 * time.Second

	routeBusyRequestCap = 11 * time.Second

	routeBusyBackoffMin = 500 * time.Millisecond
	routeBusyBackoffMax = 4 * time.Second

	routeBusyHintMin = 250 * time.Millisecond
	routeBusyHintMax = 5 * time.Second

	routeBusyBodyLimit = 4 << 10
)

type routeBusyPolicy struct {
	budget     time.Duration
	requestCap time.Duration
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	jitter     func() float64
}

var routeBusy = routeBusyPolicy{budget: routeBusyBudget, requestCap: routeBusyRequestCap, now: time.Now, sleep: sleepContext,
	jitter: rand.Float64}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type routeWait struct {
	started time.Time
	busy    bool
	retries int
	waited  time.Duration
}

func (wait routeWait) forTarget() routeWait {
	return routeWait{started: wait.started, busy: wait.busy}
}

func (wait *routeWait) elapsed() time.Duration {
	if wait.started.IsZero() {
		return 0
	}
	return routeBusy.now().Sub(wait.started)
}

func (wait *routeWait) next(hint time.Duration) (time.Duration, bool) {
	delay := hint
	if delay <= 0 {
		delay = routeBusyBackoffMax
		if wait.retries < 4 {
			delay = min(routeBusyBackoffMax, routeBusyBackoffMin<<wait.retries)
		}
	} else {
		delay = min(routeBusyHintMax, max(routeBusyHintMin, delay))
	}
	delay = time.Duration(float64(delay) * (0.75 + 0.5*routeBusy.jitter()))
	remaining := routeBusy.budget - wait.elapsed()
	if remaining < routeBusyHintMin {
		return 0, false
	}
	return min(delay, remaining), true
}

func routeBusyHint(response *http.Response) (bool, time.Duration) {
	var body struct {
		Error        string `json:"error"`
		RetryAfterMs int64  `json:"retryAfterMs"`
	}
	raw, _ := io.ReadAll(io.LimitReader(response.Body, routeBusyBodyLimit))
	if json.Unmarshal(raw, &body) != nil || body.Error != routeBusyCode {
		return false, 0
	}
	if body.RetryAfterMs > 0 {
		return true, time.Duration(min(body.RetryAfterMs, int64(routeBusyHintMax/time.Millisecond))) * time.Millisecond
	}
	if seconds, err := strconv.ParseInt(strings.TrimSpace(response.Header.Get("Retry-After")), 10, 64); err == nil && seconds > 0 {
		return true, time.Duration(min(seconds, int64(routeBusyHintMax/time.Second))) * time.Second
	}
	return true, 0
}

func resolveStorageRoute(ctx context.Context, client *http.Client, transfer contracts.RoomTransfer,
	workerID string, lease contracts.TunnelLease, index int64, contentMD5 string, now time.Time, wait *routeWait) (contracts.StorageRoute, error) {
	var route contracts.StorageRoute
	if lease.Storage == nil || !now.Before(lease.ExpiresAt) || index < transfer.ChunkStart || index > transfer.ChunkEnd {
		return route, storageFault("route_expired", "storage assignment is expired or outside its range")
	}
	if err := lease.Validate(lease.Role, lease.TargetMemberID, now); err != nil {
		return route, &storageError{class: "route_lease_invalid", message: err.Error(), cause: err}
	}
	endpoint := lease.Endpoints[0]
	payload, _ := json.Marshal(contracts.StorageRouteRequest{SchemaVersion: contracts.RoomStorageSchemaVersion,
		LeaseID: lease.LeaseID, TransferID: transfer.TransferID, LaneID: transfer.LaneID,
		Attempt: transfer.Attempt, WorkerID: workerID, ChunkIndex: index, ContentMD5: contentMD5})
	called := routeBusy.now()
	if wait.started.IsZero() {
		wait.started = called
	}
	retriesBefore := wait.retries
	for {

		requestCtx, cancel := ctx, context.CancelFunc(func() {})
		if wait.busy {
			requestCtx, cancel = context.WithTimeout(ctx, routeBusy.requestCap-wait.elapsed())
		}
		request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint.URL, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return route, storageFault("route_request_invalid", "invalid storage route request")
		}
		for key, value := range endpoint.Headers {
			request.Header.Set(key, value)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			cancel()
			return route, transportFault("route_transport", "storage route control unavailable", err)
		}
		if response.StatusCode == http.StatusOK {
			decoder := json.NewDecoder(io.LimitReader(response.Body, 128<<10))
			decoder.DisallowUnknownFields()
			err = decoder.Decode(&route)
			_ = response.Body.Close()
			cancel()
			if err != nil {
				return contracts.StorageRoute{}, storageFault("route_response_invalid", "invalid storage route response")
			}
			if wait.retries > retriesBefore {
				log.Printf("room storage route granted after busy refusals: transfer_id=%s lane_id=%s attempt=%d chunk=%d busy_retries=%d busy_wait_ms=%d",
					transfer.TransferID, transfer.LaneID, transfer.Attempt, index, wait.retries, wait.waited.Milliseconds())

				now = now.Add(routeBusy.now().Sub(called))
			}
			break
		}
		busy, hint := false, time.Duration(0)
		if response.StatusCode == http.StatusServiceUnavailable {
			busy, hint = routeBusyHint(response)
		}
		_ = response.Body.Close()
		cancel()
		fault := httpFault("route_", response.StatusCode, fmt.Sprintf("storage route control rejected assignment: HTTP %d", response.StatusCode))
		if !busy {
			return route, fault
		}
		delay, ok := wait.next(hint)
		if !ok {
			log.Printf("room storage route busy beyond its budget: transfer_id=%s lane_id=%s attempt=%d chunk=%d busy_retries=%d busy_wait_ms=%d budget_ms=%d",
				transfer.TransferID, transfer.LaneID, transfer.Attempt, index, wait.retries, wait.waited.Milliseconds(), routeBusy.budget.Milliseconds())
			return route, fault
		}
		if err := routeBusy.sleep(ctx, delay); err != nil {
			return route, transportFault("route_transport", "storage route control unavailable", err)
		}
		wait.busy = true
		wait.retries++
		wait.waited += delay

		if !now.Add(routeBusy.now().Sub(called)).Before(lease.ExpiresAt) {
			return route, storageFault("route_expired", "storage assignment is expired or outside its range")
		}
	}
	method := http.MethodPut
	if lease.Role == contracts.TunnelLeaseRoleSourceRead {
		method = http.MethodGet
	}
	offset, length := storageRange(transfer, index)
	if route.ChunkIndex != index || route.Offset != offset || route.Length != length ||
		!route.ExpiresAt.After(now) || route.ExpiresAt.After(lease.ExpiresAt) || httpsEndpoint(route.Endpoint, method) != nil {
		return contracts.StorageRoute{}, storageFault("route_mismatch", "storage route does not match the assignment")
	}
	if method == http.MethodPut && (route.PartNumber != contracts.MultipartPartNumber(index) || route.UploadID == "") {
		return contracts.StorageRoute{}, storageFault("route_no_multipart", "storage route lacks its multipart identity")
	}
	if method == http.MethodPut {
		headers := http.Header{}
		for key, value := range route.Endpoint.Headers {
			headers.Set(key, value)
		}
		if contentMD5 == "" || headers.Get("Content-MD5") != contentMD5 {
			return contracts.StorageRoute{}, storageFault("route_checksum_mismatch", "storage route checksum binding mismatch")
		}
	}
	return route, nil
}

func storageRange(transfer contracts.RoomTransfer, index int64) (int64, int64) {
	offset := index * transfer.ChunkSizeBytes
	return offset, min(transfer.ChunkSizeBytes, transfer.FileSizeBytes-offset)
}

func readStorageChunk(ctx context.Context, client *http.Client, transfer contracts.RoomTransfer,
	workerID string, index int64, now func() time.Time, wait *routeWait) ([]byte, contracts.StorageRangeResult, error) {
	route, err := resolveStorageRoute(ctx, client, transfer, workerID, transfer.SourceLease, index, "", now(), wait)
	if err != nil {
		return nil, contracts.StorageRangeResult{}, err
	}
	return readStorageRoute(ctx, client, transfer, route, index, now)
}

func readStorageRoute(ctx context.Context, client *http.Client, transfer contracts.RoomTransfer,
	route contracts.StorageRoute, index int64, now func() time.Time) ([]byte, contracts.StorageRangeResult, error) {
	lease := transfer.SourceLease
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, route.Endpoint.URL, nil)
	if err != nil {
		return nil, contracts.StorageRangeResult{}, storageFault("source_request_invalid", "invalid storage source request")
	}
	for key, value := range route.Endpoint.Headers {
		request.Header.Set(key, value)
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", route.Offset, route.Offset+route.Length-1))
	if lease.Storage.ETag != "" {
		condition := request.Header.Get("If-Match")
		if condition != "" && strings.Trim(condition, `"`) != strings.Trim(lease.Storage.ETag, `"`) {
			return nil, contracts.StorageRangeResult{}, storageFault("source_condition_mismatch", "storage source condition does not match its frozen identity")
		}
		if condition == "" {
			request.Header.Set("If-Match", `"`+strings.Trim(lease.Storage.ETag, `"`)+`"`)
		}
	}
	response, err := storagehttp.Get(client, request)
	if err != nil {
		return nil, contracts.StorageRangeResult{}, transportFault("source_transport", "storage source read failed", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusPreconditionFailed {
		return nil, contracts.StorageRangeResult{}, errors.New("room_storage_source_mutated")
	}
	expectedRange := fmt.Sprintf("bytes %d-%d/%d", route.Offset, route.Offset+route.Length-1, transfer.FileSizeBytes)
	if response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Range") != expectedRange {
		return nil, contracts.StorageRangeResult{}, storageFault("source_range_mismatch_http_"+strconv.Itoa(response.StatusCode), "storage source did not return the assigned range")
	}
	etag, version := response.Header.Get("ETag"), response.Header.Get("x-amz-version-id")
	if (lease.Storage.ETag != "" && strings.Trim(etag, `"`) != strings.Trim(lease.Storage.ETag, `"`)) ||
		(lease.Storage.VersionID != "" && version != lease.Storage.VersionID) {
		return nil, contracts.StorageRangeResult{}, errors.New("room_storage_source_mutated")
	}
	if response.ContentLength >= 0 && response.ContentLength != route.Length {
		return nil, contracts.StorageRangeResult{}, storageFault("source_length_mismatch", "storage source range length mismatch")
	}
	payload, err := storagehttp.ReadExact(response.Body, route.Length)
	if errors.Is(err, storagehttp.ErrLengthMismatch) {
		return nil, contracts.StorageRangeResult{}, storageFault("source_length_mismatch", "storage source range length mismatch")
	}
	if err != nil {
		return nil, contracts.StorageRangeResult{}, transportFault("source_body", "storage source range read failed", err)
	}
	digest := sha256.Sum256(payload)
	return payload, contracts.StorageRangeResult{LeaseID: lease.LeaseID, MemberID: lease.Storage.MemberID,
		Role: lease.Role, ChunkIndex: index, Offset: route.Offset, Length: route.Length, RangeSHA256: hex.EncodeToString(digest[:]),
		ETag: etag, VersionID: version, CompletedAt: now().UTC()}, nil
}

func writeStorageChunk(ctx context.Context, client *http.Client, transfer contracts.RoomTransfer,
	workerID string, target contracts.RoomTransferDestination, index int64, payload []byte, rangeSHA256, contentMD5 string,
	now func() time.Time, wait routeWait) (contracts.StorageRangeResult, error) {

	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return contracts.StorageRangeResult{}, err
		}
		route, err := resolveStorageRoute(ctx, client, transfer, workerID, target.Lease, index, contentMD5, now(), &wait)
		if err != nil {
			return contracts.StorageRangeResult{}, err
		}
		if int64(len(payload)) != route.Length {
			return contracts.StorageRangeResult{}, storageFault("length_mismatch", "storage destination range length mismatch")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, route.Endpoint.URL, bytes.NewReader(payload))
		if err != nil {
			return contracts.StorageRangeResult{}, storageFault("request_invalid", "invalid storage destination request")
		}
		for key, value := range route.Endpoint.Headers {
			request.Header.Set(key, value)
		}
		if request.Header.Get("Content-Type") == "" {
			request.Header.Set("Content-Type", "application/octet-stream")
		}
		response, err := client.Do(request)
		if err != nil {
			last = transportFault("transport", "storage destination write failed", err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxReceiptBytes))
		_ = response.Body.Close()
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			etag := response.Header.Get("ETag")
			if etag == "" {
				return contracts.StorageRangeResult{}, storageFault("no_etag", "storage destination returned no part identity")
			}
			return contracts.StorageRangeResult{LeaseID: target.Lease.LeaseID, MemberID: target.MemberID,
				Role: target.Lease.Role, ChunkIndex: index, Offset: route.Offset, Length: route.Length,
				RangeSHA256: rangeSHA256, ETag: etag, UploadID: route.UploadID, PartNumber: route.PartNumber, CompletedAt: now().UTC()}, nil
		}
		last = httpFault("", response.StatusCode, fmt.Sprintf("storage destination returned HTTP %d", response.StatusCode))
		if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusRequestTimeout && response.StatusCode != http.StatusTooManyRequests && response.StatusCode < 500 {
			break
		}
	}
	return contracts.StorageRangeResult{}, last
}

type StorageLeg struct {
	TransferID     string
	LaneID         string
	Attempt        int64
	WorkerID       string
	FileSizeBytes  int64
	ChunkSizeBytes int64
	Lease          contracts.TunnelLease
}

func (leg StorageLeg) ChunkCount() int64 {
	if leg.FileSizeBytes <= 0 || leg.ChunkSizeBytes <= 0 {
		return 0
	}
	return (leg.FileSizeBytes + leg.ChunkSizeBytes - 1) / leg.ChunkSizeBytes
}

func (leg StorageLeg) Range(index int64) (int64, int64) {
	return contracts.ChunkRange(leg.FileSizeBytes, leg.ChunkSizeBytes, index)
}

func (leg StorageLeg) transfer() contracts.RoomTransfer {
	transfer := contracts.RoomTransfer{SchemaVersion: contracts.RoomStorageSchemaVersion, TransferID: leg.TransferID,
		LaneID: leg.LaneID, Attempt: leg.Attempt, FileSizeBytes: leg.FileSizeBytes, ChunkSizeBytes: leg.ChunkSizeBytes,
		ChunkCount: leg.ChunkCount(), ChunkStart: 0, ChunkEnd: leg.ChunkCount() - 1}
	if leg.Lease.Role == contracts.TunnelLeaseRoleSourceRead {
		transfer.SourceLease = leg.Lease
	}
	return transfer
}

func NewStorageClient() *http.Client { return storageHTTPClient() }

func ReadStorageRange(ctx context.Context, client *http.Client, leg StorageLeg, index int64, now func() time.Time) ([]byte, contracts.StorageRangeResult, error) {
	if leg.Lease.Role != contracts.TunnelLeaseRoleSourceRead || leg.Lease.Storage == nil {
		return nil, contracts.StorageRangeResult{}, storageFault("route_lease_invalid", "storage leg is not a storage source")
	}
	return readStorageChunk(ctx, client, leg.transfer(), leg.WorkerID, index, now, &routeWait{})
}

func WriteStorageRange(ctx context.Context, client *http.Client, leg StorageLeg, index int64, payload []byte, now func() time.Time) (contracts.StorageRangeResult, error) {
	if leg.Lease.Role != contracts.TunnelLeaseRoleTargetWrite || leg.Lease.Storage == nil {
		return contracts.StorageRangeResult{}, storageFault("route_lease_invalid", "storage leg is not a storage destination")
	}
	md5Digest := md5.Sum(payload)
	rangeDigest := sha256.Sum256(payload)
	target := contracts.RoomTransferDestination{MemberID: leg.Lease.Storage.MemberID, Lease: leg.Lease}
	return writeStorageChunk(ctx, client, leg.transfer(), leg.WorkerID, target, index, payload,
		hex.EncodeToString(rangeDigest[:]), base64.StdEncoding.EncodeToString(md5Digest[:]), now, routeWait{})
}

func StorageFailure(err error) (string, string) {
	return storageFailureCode(err), storageFailureClass(err)
}
