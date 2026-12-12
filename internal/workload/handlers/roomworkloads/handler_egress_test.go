package roomworkloads

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestDefaultClientRefusesNonPublicAddresses(t *testing.T) {
	var hits atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer source.Close()
	lease := contracts.RoomPathLease{Endpoints: []contracts.HTTPEndpoint{{URL: source.URL + "/source", Method: http.MethodGet}}}
	if _, err := NewMessageHandler(nil).readSource(context.Background(), lease, 1024); err == nil {
		t.Fatal("room workload client reached a loopback address")
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d requests", hits.Load())
	}
}
