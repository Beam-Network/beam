package distribution

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestDistributionStreamsOneSourceRangeThroughCircuitToManyDestinations(t *testing.T) {
	content := []byte("one-source-range-fanned-out-to-many-destinations")
	offset, length := int64(4), int64(24)
	rangeBytes := content[offset : offset+length]
	digest := sha256.Sum256(rangeBytes)
	var sourceReads atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		sourceReads.Add(1)
		if request.Header.Get("Range") != "bytes=4-27" {
			t.Errorf("range=%q", request.Header.Get("Range"))
		}
		response.WriteHeader(http.StatusPartialContent)
		_, _ = response.Write(rangeBytes)
	}))
	defer source.Close()
	var mu sync.Mutex
	uploads := make(map[string][]byte)
	destination := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			body, _ := io.ReadAll(request.Body)
			mu.Lock()
			uploads[id] = body
			mu.Unlock()
			response.WriteHeader(http.StatusOK)
		}))
	}
	destinationA, destinationB := destination("a"), destination("b")
	defer destinationA.Close()
	defer destinationB.Close()

	identityA, keyA := distributionIdentity(t, "worker-a")
	identityB, keyB := distributionIdentity(t, "worker-b")
	tableA, _ := circuit.OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := circuit.OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := circuit.NewService(identityA, keyA, tableA)
	serviceB, _ := circuit.NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpointA, _ := serviceA.Listen(ctx, "127.0.0.1:0")
	endpointB, _ := serviceB.Listen(ctx, "127.0.0.1:0")
	token, _ := circuit.NewToken()
	plan := circuit.Plan{
		CircuitID: "distribution-test", WorkloadID: "distribution_work", PlanVersion: 1, Token: token,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []circuit.Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID, Endpoint: endpointB},
		},
	}
	if err := serviceA.Upsert(plan); err != nil {
		t.Fatal(err)
	}
	if err := serviceB.Upsert(plan); err != nil {
		t.Fatal(err)
	}
	handlerA := NewHandler(func() Transport { return serviceA }, http.DefaultClient)
	handlerB := NewHandler(func() Transport { return serviceB }, http.DefaultClient)
	rootPayload, _ := json.Marshal(contracts.DistributionTransfer{
		TransferID: "test", CircuitID: plan.CircuitID, Root: true,
		Source: &contracts.HTTPEndpoint{URL: source.URL}, Offset: offset, Length: length,
		ExpectedSHA256: hex.EncodeToString(digest[:]),
		Children:       []contracts.DistributionChild{{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID}},
	})
	leafPayload, _ := json.Marshal(contracts.DistributionTransfer{
		TransferID: "test", CircuitID: plan.CircuitID, ParentNodeID: identityA.NodeID, Length: length,
		ExpectedSHA256: hex.EncodeToString(digest[:]), Destinations: []contracts.DistributionDestination{
			{DestinationID: "a", Endpoint: contracts.HTTPEndpoint{URL: destinationA.URL}},
			{DestinationID: "b", Endpoint: contracts.HTTPEndpoint{URL: destinationB.URL}},
		},
	})
	rootSpec := domain.Spec{WorkloadID: plan.WorkloadID, Identity: identityA, Payload: rootPayload}
	leafSpec := domain.Spec{WorkloadID: plan.WorkloadID, Identity: identityB, Payload: leafPayload}
	type execution struct {
		result domain.Result
		err    error
	}
	leafDone := make(chan execution, 1)
	go func() {
		result, err := handlerB.Execute(ctx, leafSpec)
		leafDone <- execution{result: result, err: err}
	}()
	rootResult, err := handlerA.Execute(ctx, rootSpec)
	if err != nil {
		t.Fatal(err)
	}
	leafResult := <-leafDone
	if leafResult.err != nil {
		t.Fatal(leafResult.err)
	}
	if sourceReads.Load() != 1 || rootResult.BytesProcessed != length || leafResult.result.BytesProcessed != length {
		t.Fatalf("reads=%d root=%+v leaf=%+v", sourceReads.Load(), rootResult, leafResult.result)
	}
	mu.Lock()
	defer mu.Unlock()
	if string(uploads["a"]) != string(rangeBytes) || string(uploads["b"]) != string(rangeBytes) {
		t.Fatalf("uploads=%q/%q", uploads["a"], uploads["b"])
	}
}

func distributionIdentity(t *testing.T, workerID string) (domain.Identity, ed25519.PrivateKey) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Identity{WorkerID: workerID, OrchestratorID: "orchestrator", NodeID: circuit.NodeID(publicKey)}, privateKey
}
