package room

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomHandlerAuthenticatesAndRelaysBoundedDatagrams(t *testing.T) {
	handler := NewHandler(Config{})
	payload, _ := json.Marshal(contracts.RoomAssignment{
		RoomID: "room-1", Role: "relay", Protocol: "udp", ListenAddress: "127.0.0.1:0",
		Members: map[string]string{"alice": "alice-token", "bob": "bob-token"}, MaxDatagramBytes: 1200,
	})
	spec := domain.Spec{WorkloadID: "room-1", AttemptID: "assignment-1", Kind: domain.KindRoomMedia, Payload: payload}
	ctx, cancel := context.WithCancel(context.Background())
	var checkpointMu sync.Mutex
	var durable domain.Checkpoint
	ctx = workloadcheckpoint.WithManager(ctx, &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}, func(value domain.Checkpoint) error {
		checkpointMu.Lock()
		durable = value
		checkpointMu.Unlock()
		return nil
	})
	done := make(chan error, 1)
	go func() { _, err := handler.Execute(ctx, spec); done <- err }()
	activation := waitRoomActivation(t, handler, spec.Key())
	relay, _ := net.ResolveUDPAddr("udp", activation.Address)
	alice, err := net.DialUDP("udp", nil, relay)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	bob, err := net.DialUDP("udp", nil, relay)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	registerMessage := inboundDatagram{MemberID: "bob", Sequence: 1, Payload: []byte("ready")}
	registerMessage.MAC = datagramMAC("bob-token", "room-1", "bob", 1, registerMessage.Payload)
	register, _ := json.Marshal(registerMessage)
	_, _ = bob.Write(register)
	time.Sleep(20 * time.Millisecond)
	inbound := inboundDatagram{MemberID: "alice", Sequence: 1, Payload: []byte("media")}
	inbound.MAC = datagramMAC("alice-token", "room-1", "alice", 1, inbound.Payload)
	message, _ := json.Marshal(inbound)
	_, _ = alice.Write(message)
	_ = bob.SetReadDeadline(time.Now().Add(time.Second))
	buffer := make([]byte, 4096)
	read, err := bob.Read(buffer)
	if err != nil {
		t.Fatal(err)
	}
	var outbound outboundDatagram
	if err := json.Unmarshal(buffer[:read], &outbound); err != nil {
		t.Fatal(err)
	}
	if outbound.RoomID != "room-1" || outbound.MemberID != "alice" || string(outbound.Payload) != "media" {
		t.Fatalf("unexpected room datagram: %+v", outbound)
	}
	if outbound.MAC != datagramMAC("bob-token", "room-1", "alice", 1, []byte("media")) {
		t.Fatal("relay datagram MAC was not bound to the receiving member")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	checkpointMu.Lock()
	defer checkpointMu.Unlock()
	var resume roomCheckpoint
	if durable.Schema != roomCheckpointSchema || json.Unmarshal(durable.Payload, &resume) != nil || resume.LastSequence["alice"] != 1 || resume.LastSequence["bob"] != 1 {
		t.Fatalf("room anti-replay checkpoint was not durable: %+v", durable)
	}
}

func waitRoomActivation(t *testing.T, handler *Handler, key string) Activation {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if activation, ok := handler.Activation(key); ok {
			return activation
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("room did not activate")
	return Activation{}
}
