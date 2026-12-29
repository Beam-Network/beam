package roomworkloads

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestMessageHandlerReadsOnceAndReportsEveryDestination(t *testing.T) {
	var sourceReads atomic.Int32
	record, _ := json.Marshal(messageRecord{MessageID: "message-1", Ciphertext: []byte("ciphertext")})
	source := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sourceReads.Add(1)
		_, _ = writer.Write(record)
	}))
	defer source.Close()
	delivered := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) }))
	defer delivered.Close()
	failed := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "offline", http.StatusServiceUnavailable)
	}))
	defer failed.Close()
	now := time.Now().UTC()
	lease := func(id, member, endpoint string) contracts.RoomPathLease {
		return contracts.RoomPathLease{PathID: id, Role: "target",
			TargetMemberID: member, Protocol: "room.message/1", Endpoints: []contracts.HTTPEndpoint{{URL: endpoint}}, ExpiresAt: now.Add(time.Hour)}
	}
	payload, _ := json.Marshal(contracts.RoomWorkerSpec[contracts.MessageUnitDetails]{Schema: contracts.RoomWorkloadSchema,
		Identity: contracts.RoomWorkloadIdentity{WorkloadID: "work-1", UnitID: "unit-1"},
		Source: contracts.RoomPathLease{PathID: "source", Role: "source", Protocol: "room.message/1",
			Endpoints: []contracts.HTTPEndpoint{{URL: source.URL}}, ExpiresAt: now.Add(time.Hour)},
		Targets: []contracts.RoomWorkerTarget{{MemberID: "bob", Path: lease("bob", "bob", delivered.URL)},
			{MemberID: "carol", Path: lease("carol", "carol", failed.URL)}}, Details: contracts.MessageUnitDetails{
			MessageID: "message-1", ContentType: "application/json", SizeBytes: int64(len("ciphertext"))}})
	handler := NewMessageHandler(http.DefaultClient)
	result, err := handler.Execute(context.Background(), domain.Spec{Kind: domain.KindRoomMessage, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var details contracts.MessageProgressDetails
	if err := json.Unmarshal([]byte(result.Outputs["room_result_details"]), &details); err != nil {
		t.Fatal(err)
	}
	if sourceReads.Load() != 1 || len(details.Deliveries) != 2 || details.Deliveries[0].State != "delivered" || details.Deliveries[1].State != "failed" {
		t.Fatalf("reads=%d details=%+v", sourceReads.Load(), details)
	}
}
