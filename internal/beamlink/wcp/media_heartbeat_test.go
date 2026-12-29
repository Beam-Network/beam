package wcp

import (
	"bytes"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestHeartbeatMediaFieldsAnOrchestratorDoesNotKnowAreDropped(t *testing.T) {
	registry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-transcode-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	if err := registry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: identity.WorkerID,
		NodeID: identity.NodeID, Status: "active"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer("orchestrator-1", registry, 1)
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte(`{"identity":{"worker_id":"worker-transcode-1","orchestrator_id":"orchestrator-1","node_id":"node-1"},` +
		`"status":"active","capabilities":[],"total":{},"available":{},"plan_version":1,"event_cursor":0,"later_field":true,` +
		`"media":{"worker_id":"worker-transcode-1","roles":["media.transcode"],"region_claim":"weur","public_ipv4":"203.0.113.10",` +
		`"public_ipv6":null,"udp_port_range":null,"ports":{"https":443,"rtmp":null,"rtmps":null,"srt":null},` +
		`"egress":{"declared_mbps":1000,"measured_mbps":null,"measured_at_ms":null},` +
		`"ingress":{"declared_mbps":1000,"measured_mbps":null,"measured_at_ms":null},` +
		`"gpu":{"vendor":"nvidia","model":"NVIDIA RTX A4000","encoder":"nvenc","max_encoder_sessions":8},"cache":null,` +
		`"load":{"cpu_ratio":0.3,"egress_mbps":0,"ingress_mbps":0,"sessions":0,"subscribers":0,"encoder_sessions":2,` +
		`"cache_used_bytes":0,"gpu_ratio":0.42,"memory_used_bytes":3221225472,"later_ratio":0.5},` +
		`"edge_hostname":null,"later_capacity":{"x":1}}}`)
	session := &Session{workerID: identity.WorkerID, identity: identity}
	if err := server.handleHeartbeat(session, Envelope{Type: TypeHeartbeat, Payload: payload}); err != nil {
		t.Fatalf("a heartbeat with fields this build does not know was refused: %v", err)
	}
	if !session.media.Load() {
		t.Fatal("the session lost the Worker's media capacity")
	}
	observation, ok := registry.Observation(identity.WorkerID)
	if !ok || observation.Media == nil || observation.Media.Load.EncoderSessions != 2 || observation.Media.Load.GPURatio == nil ||
		observation.Media.Load.MemoryUsedBytes == nil || *observation.Media.Load.MemoryUsedBytes != 3221225472 {
		t.Fatalf("observed media capacity %+v", observation.Media)
	}
	encoded, err := mediacontracts.MarshalWire(*observation.Media)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"later_ratio", "later_capacity"} {
		if bytes.Contains(encoded, []byte(field)) {
			t.Fatalf("the capacity the Orchestrator reports carries %s: %s", field, encoded)
		}
	}
}
