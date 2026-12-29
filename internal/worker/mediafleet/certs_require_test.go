package mediafleet

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type sentRequests struct {
	mu       sync.Mutex
	requests []mediacontracts.CertRequest
}

func (s *sentRequests) send(messageType string, payload json.RawMessage) error {
	var request mediacontracts.CertRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	return nil
}

func (s *sentRequests) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *sentRequests) last() mediacontracts.CertRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[len(s.requests)-1]
}

func issue(t *testing.T, request mediacontracts.CertRequest) mediacontracts.CertResult {
	t.Helper()
	block, _ := pem.Decode([]byte(request.CSRPEM))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	now := time.Now().Add(-time.Minute)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: csr.DNSNames, NotBefore: now, NotAfter: now.Add(90 * 24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, csr.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	chain := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	renew := now.Add(60 * 24 * time.Hour).UnixMilli()
	return mediacontracts.CertResult{Type: mediacontracts.CertResultType, SchemaVersion: mediacontracts.EdgeCertSchema, RequestID: request.RequestID,
		WorkerID: request.WorkerID, Hostname: request.Hostname, Status: "issued", CertificatePEM: &chain, RenewAfterMS: &renew}
}

func csrKey(t *testing.T, request mediacontracts.CertRequest) string {
	t.Helper()
	block, _ := pem.Decode([]byte(request.CSRPEM))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(csr.PublicKey)
	return string(der)
}

const edgeHost = "worker-edge-9.edge.example.net"

func TestRequireAsksFreshCertificateDespiteStoredOne(t *testing.T) {
	sent := &sentRequests{}
	dir := t.TempDir()
	certs, err := newCertificates("worker-edge-9", dir, sent.send)
	if err != nil {
		t.Fatal(err)
	}
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	first := sent.last()
	if err := certs.handleResult(issue(t, first)); err != nil {
		t.Fatal(err)
	}

	certs, err = newCertificates("worker-edge-9", dir, sent.send)
	if err != nil {
		t.Fatal(err)
	}
	before := sent.count()
	if err := certs.Ensure(edgeHost); err != nil || sent.count() != before {
		t.Fatalf("a stored valid certificate must not be requested again on its own (err %v)", err)
	}
	stored := certs.Certificate(edgeHost)
	if stored == nil {
		t.Fatal("stored certificate not loaded")
	}

	if err := certs.Require(edgeHost); err != nil {
		t.Fatal(err)
	}
	if sent.count() != before+1 {
		t.Fatalf("Require sent %d requests, want 1", sent.count()-before)
	}
	fresh := sent.last()
	if fresh.Hostname != edgeHost || fresh.RequestID == first.RequestID || csrKey(t, fresh) != csrKey(t, first) {
		t.Fatal("the fresh request is a new request with the same key")
	}
	if certs.Certificate(edgeHost) != stored {
		t.Fatal("the stored certificate keeps serving until the new one arrives")
	}

	if err := certs.Require(edgeHost); err != nil || sent.count() != before+1 {
		t.Fatal("a request in flight must not be duplicated")
	}
	if err := certs.handleResult(issue(t, fresh)); err != nil {
		t.Fatal(err)
	}
	if certs.Certificate(edgeHost) == stored {
		t.Fatal("the fresh certificate must replace the stored one")
	}
	if err := certs.Require(edgeHost); err != nil || sent.count() != before+1 {
		t.Fatal("a second forced request within 10 minutes must not be sent (CA duplicate limit)")
	}

	if err := certs.Require("worker-other.edge.example.net"); err != nil || sent.count() != before+1 {
		t.Fatal("a host of another Worker must be ignored")
	}
}

func TestCapacityAckForwardsCertificatesRequired(t *testing.T) {
	sent := &sentRequests{}
	certs, err := newCertificates("worker-edge-9", "", sent.send)
	if err != nil {
		t.Fatal(err)
	}
	domain := "example.net"
	fleet := &Fleet{config: Config{WorkerID: "worker-edge-9"}, certs: certs, hostOwners: map[string]map[string]bool{}}
	ack := mediacontracts.MediaAck{Type: mediacontracts.CapacityReportAckType, Accepted: true, EdgeDomain: &domain}
	if err := fleet.applyCapacityAck(ack); err != nil {
		t.Fatal(err)
	}
	if sent.count() != 1 || sent.last().Hostname != edgeHost {
		t.Fatalf("first ack: %d requests", sent.count())
	}
	if err := certs.handleResult(issue(t, sent.last())); err != nil {
		t.Fatal(err)
	}
	ack.CertificatesRequired = []string{strings.ToUpper(edgeHost), "worker-other.edge.example.net"}
	if err := fleet.applyCapacityAck(ack); err != nil {
		t.Fatal(err)
	}
	if sent.count() != 2 || sent.last().Hostname != edgeHost {
		t.Fatalf("certificates_required: %d requests", sent.count())
	}
}

func TestBusyRetriesShortly(t *testing.T) {
	sent := &sentRequests{}
	certs, err := newCertificates("worker-edge-9", "", sent.send)
	if err != nil {
		t.Fatal(err)
	}
	defer certs.stop()
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	reason := "busy"
	refuse := func() time.Duration {
		request := sent.last()
		before := time.Now()
		if err := certs.handleResult(mediacontracts.CertResult{Type: mediacontracts.CertResultType, SchemaVersion: mediacontracts.EdgeCertSchema,
			RequestID: request.RequestID, WorkerID: "worker-edge-9", Hostname: edgeHost, Status: "refused", Reason: &reason}); err != nil {
			t.Fatal(err)
		}
		certs.mu.Lock()
		defer certs.mu.Unlock()
		return certs.hosts[edgeHost].retryAfter.Sub(before)
	}
	if wait := refuse(); wait < 14*time.Second || wait > 16*time.Second {
		t.Fatalf("first busy wait %v, want 15 s", wait)
	}

	certs.mu.Lock()
	host := certs.hosts[edgeHost]
	host.retryAfter = time.Time{}
	_ = certs.requestLocked(edgeHost, host, time.Now())
	certs.mu.Unlock()
	if wait := refuse(); wait < 29*time.Second || wait > 31*time.Second {
		t.Fatalf("second busy wait %v, want 30 s", wait)
	}
}

func TestFreshRequestKeepsKeySoAnOpenRequestsCertificatePairs(t *testing.T) {
	sent := &sentRequests{}
	certs, err := newCertificates("worker-edge-9", "", sent.send)
	if err != nil {
		t.Fatal(err)
	}
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	r1 := sent.last()
	if err := certs.handleResult(issue(t, r1)); err != nil {
		t.Fatal(err)
	}

	certs.mu.Lock()
	certs.hosts[edgeHost].forcedAt = time.Time{}
	certs.mu.Unlock()
	if err := certs.Require(edgeHost); err != nil {
		t.Fatal(err)
	}
	r2 := sent.last()
	late := issue(t, r1)
	if err := certs.handleResult(late); err != nil {
		t.Fatalf("the certificate of an open request must pair with the key: %v", err)
	}
	served := certs.Served()
	if len(served) != 1 || served[0].Hostname != edgeHost || len(served[0].SHA256) != 64 {
		t.Fatalf("served = %+v", served)
	}
	block, _ := pem.Decode([]byte(*late.CertificatePEM))
	if want := sha256Hex(block.Bytes); served[0].SHA256 != want {
		t.Fatalf("served digest %s, want the installed leaf %s", served[0].SHA256, want)
	}
	if csrKey(t, r2) != csrKey(t, r1) {
		t.Fatal("R2 must reuse the key")
	}
}

func TestReleasedHostBacksOffLong(t *testing.T) {
	sent := &sentRequests{}
	certs, err := newCertificates("worker-edge-9", "", sent.send)
	if err != nil {
		t.Fatal(err)
	}
	defer certs.stop()
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	if err := certs.handleResult(issue(t, sent.last())); err != nil {
		t.Fatal(err)
	}
	reason := "hostname_not_assigned"
	var wait time.Duration
	for range 3 {
		certs.mu.Lock()
		host := certs.hosts[edgeHost]
		host.retryAfter = time.Time{}
		_ = certs.requestLocked(edgeHost, host, time.Now())
		certs.mu.Unlock()
		request := sent.last()
		before := time.Now()
		if err := certs.handleResult(mediacontracts.CertResult{Type: mediacontracts.CertResultType, SchemaVersion: mediacontracts.EdgeCertSchema,
			RequestID: request.RequestID, WorkerID: "worker-edge-9", Hostname: edgeHost, Status: "refused", Reason: &reason}); err != nil {
			t.Fatal(err)
		}
		certs.mu.Lock()
		wait = certs.hosts[edgeHost].retryAfter.Sub(before)
		certs.mu.Unlock()
	}
	if wait < 5*time.Hour {
		t.Fatalf("third refusal of a held host waits %v, want 6 h", wait)
	}

	before := sent.count()
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	certs.mu.Lock()
	reset := certs.hosts[edgeHost].retryAfter.IsZero()
	certs.mu.Unlock()
	if !reset || sent.count() != before {
		t.Fatalf("Ensure resets the backoff (reset %v) and a valid certificate needs no request (%d sent)", reset, sent.count()-before)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
