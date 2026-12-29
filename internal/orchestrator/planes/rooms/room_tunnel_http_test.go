package rooms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
)

func TestRoomTunnelHTTPProvisionerRedeemsSignedIntentWithoutWorkerCredential(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/room-transfer/leases/redeem" || request.Header.Get("Authorization") != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var redemption roomtransfer.RedeemRequest
		if err := json.NewDecoder(request.Body).Decode(&redemption); err != nil || redemption.WorkerID != "worker-1" {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "lease": map[string]any{
			"lease_id": "lease-1", "intent_id": "intent-1", "role": "source_read", "protocol": "https",
		}})
	}))
	defer server.Close()
	provisioner, err := NewRoomTunnelHTTPProvisioner(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := provisioner.Redeem(context.Background(), roomtransfer.RedeemRequest{WorkerID: "worker-1"})
	if err != nil || lease.LeaseID != "lease-1" {
		t.Fatalf("lease=%+v err=%v", lease, err)
	}
}
