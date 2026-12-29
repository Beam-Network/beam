package session

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func routerTestControl(t *testing.T) (*Control, *fakePlane, *sessiontest.FakeConn) {
	t.Helper()
	connection := &sessiontest.FakeConn{}
	plane := newTransferPlane(true)
	control := NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "https://orchestrator.test",
		RequestTimeout: time.Second}, connection, plane)
	control.families = newControlFamilies()
	return control, plane, connection
}

func TestControlRouterSubscribesTheConfiguredFamiliesInOrder(t *testing.T) {
	control, _, _ := routerTestControl(t)
	router := control.newRouter(nil)
	want := []string{"task_offer_batch", "task_offer_batch_cancel", contracts.StorageProbeRelayOpenType,
		contracts.StorageProbeRelayDataType, contracts.StorageProbeRelayCloseType}
	if !slices.Equal(router.types, want) {
		t.Fatalf("router types=%v want %v", router.types, want)
	}
	for _, messageType := range want {
		relay := messageType != "task_offer_batch" && messageType != "task_offer_batch_cancel"
		if router.relayType(messageType) != relay {
			t.Fatalf("%s: relay queue=%t want %t", messageType, router.relayType(messageType), relay)
		}
	}
	if err := router.dispatch(context.Background(), "room_task_offer_batch", nil); err == nil {
		t.Fatal("a type of a family that is not configured was routed")
	}
}

func TestControlRouterRefusesOffersOfADetachedFamilyOnly(t *testing.T) {
	control, plane, _ := routerTestControl(t)
	router := control.newRouter(nil)
	ctx := context.Background()
	offer := sessiontest.Payload(t, map[string]any{"type": "task_offer_batch", "batch_id": "batch-1"})

	control.families.set(FamilyTransfers, false)
	if err := router.dispatch(ctx, "task_offer_batch", offer); err != nil {
		t.Fatalf("a detached family's offer is not an error: %v", err)
	}
	if plane.count("task_offer_batch") != 0 {
		t.Fatal("an offer of a detached family reached its plane")
	}

	cancel := sessiontest.Payload(t, map[string]any{"type": "task_offer_batch_cancel", "batch_ids": []string{"batch-2"}})
	if err := router.dispatch(ctx, "task_offer_batch_cancel", cancel); err != nil {
		t.Fatal(err)
	}
	if plane.count("task_offer_batch_cancel") != 1 {
		t.Fatal("a cancellation was dropped while its family was detached")
	}

	control.families.set(FamilyTransfers, true)
	if err := router.dispatch(ctx, "task_offer_batch", offer); err != nil {
		t.Fatal(err)
	}
	if plane.count("task_offer_batch") != 1 {
		t.Fatal("an offer of a family attached again did not reach its plane")
	}
}

func TestDetachedRelayOpenIsRefusedByItsRoute(t *testing.T) {
	control, plane, _ := routerTestControl(t)
	router := control.newRouter(nil)
	open := sessiontest.Payload(t, map[string]any{"type": contracts.StorageProbeRelayOpenType, "relay_id": "relay-1"})

	control.families.set(FamilyStorageProbeRelay, false)
	if err := router.dispatch(context.Background(), contracts.StorageProbeRelayOpenType, open); err != nil {
		t.Fatal(err)
	}
	if plane.refusals() != 1 || plane.count(contracts.StorageProbeRelayOpenType) != 0 {
		t.Fatalf("detached relay open: refused %d, handled %d; want refused once", plane.refusals(),
			plane.count(contracts.StorageProbeRelayOpenType))
	}
	data := sessiontest.Payload(t, map[string]any{"type": contracts.StorageProbeRelayDataType, "relay_id": "relay-1",
		"seq": 0, "data": "AA"})
	if err := router.dispatch(context.Background(), contracts.StorageProbeRelayDataType, data); err != nil {
		t.Fatal(err)
	}
	if forwarded := plane.count(contracts.StorageProbeRelayDataType); forwarded != 1 {
		t.Fatalf("relay data frames handled=%d while detached, want 1", forwarded)
	}

	control.families.set(FamilyStorageProbeRelay, true)
	if err := router.dispatch(context.Background(), contracts.StorageProbeRelayOpenType, open); err != nil {
		t.Fatal(err)
	}
	if plane.refusals() != 1 || plane.count(contracts.StorageProbeRelayOpenType) != 1 {
		t.Fatal("attached relay open was refused as detached")
	}
}

func TestCapabilityManifestFollowsAttachedFamilies(t *testing.T) {
	control, _, _ := routerTestControl(t)
	now := time.Now().UTC()
	advertises := func(capability string) bool {
		return slices.Contains(control.CapabilityManifest(now).Capabilities, capability)
	}
	if !advertises(contracts.TransferMultipartCapability) || !advertises(contracts.StorageProbeRelayCapability) {
		t.Fatalf("attached families missing: %v", control.CapabilityManifest(now).Capabilities)
	}
	control.families.set(FamilyTransfers, false)
	manifest := control.CapabilityManifest(now)
	if advertises(contracts.TransferMultipartCapability) || !advertises(contracts.StorageProbeRelayCapability) {
		t.Fatalf("detaching transfers must withdraw transfer.* only: %v", manifest.Capabilities)
	}
	if manifest.Capacity.AvailableConnections != 0 {
		t.Fatalf("relays alone must not advertise room capacity: %+v", manifest.Capacity)
	}
	control.families.set(FamilyStorageProbeRelay, false)
	if capabilities := control.CapabilityManifest(now).Capabilities; len(capabilities) != 0 {
		t.Fatalf("every family detached, still advertised: %v", capabilities)
	}
	control.families.set(FamilyTransfers, true)
	control.families.set(FamilyStorageProbeRelay, true)
	if !advertises(contracts.TransferMultipartCapability) || !advertises(contracts.StorageProbeRelayCapability) {
		t.Fatalf("families attached again were not advertised: %v", control.CapabilityManifest(now).Capabilities)
	}
}

func TestHeartbeatPublishesAFamilyChangeAtOnce(t *testing.T) {
	interval := controlHeartbeatInterval
	controlHeartbeatInterval = time.Hour
	t.Cleanup(func() { controlHeartbeatInterval = interval })
	control, _, connection := routerTestControl(t)
	if err := control.publishCapability(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	failures := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		control.runHeartbeat(ctx, failures)
		close(stopped)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	updates := func() []sessiontest.Request {
		var found []sessiontest.Request
		for _, request := range connection.Requests() {
			if request.Payload["type"] == "capability_update" {
				found = append(found, request)
			}
		}
		return found
	}
	waitUpdates := func(count int) []sessiontest.Request {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if found := updates(); len(found) >= count {
				return found
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("capability_update not published at once: %d of %d", len(updates()), count)
		return nil
	}
	capabilities := func(request sessiontest.Request) []string {
		var list []string
		for _, value := range request.Payload["capabilities"].([]any) {
			list = append(list, fmt.Sprint(value))
		}
		return list
	}

	time.Sleep(2 * time.Millisecond)
	control.families.set(FamilyTransfers, false)
	found := waitUpdates(2)
	if slices.Contains(capabilities(found[1]), contracts.TransferMultipartCapability) {
		t.Fatalf("detached transfers still published: %v", capabilities(found[1]))
	}
	first, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(found[0].Payload["observed_at"]))
	second, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(found[1].Payload["observed_at"]))
	if !second.After(first) {
		t.Fatalf("observed_at did not move: %v then %v", found[0].Payload["observed_at"], found[1].Payload["observed_at"])
	}
	control.families.set(FamilyTransfers, true)
	found = waitUpdates(3)
	if !slices.Contains(capabilities(found[2]), contracts.TransferMultipartCapability) {
		t.Fatalf("transfers attached again not published: %v", capabilities(found[2]))
	}

	control.families.set(FamilyTransfers, true)
	time.Sleep(20 * time.Millisecond)
	if count := len(updates()); count != 3 {
		t.Fatalf("an unchanged family published capability_update: %d updates", count)
	}
	select {
	case err := <-failures:
		t.Fatalf("heartbeat failed: %v", err)
	default:
	}
}

func TestControlFamiliesAttachDetachUnderLoad(t *testing.T) {
	control, plane, _ := routerTestControl(t)
	router := control.newRouter(nil)
	ctx := context.Background()
	data := sessiontest.Payload(t, map[string]any{"type": contracts.StorageProbeRelayDataType, "relay_id": "relay-1",
		"seq": 0, "data": "AA"})
	open := sessiontest.Payload(t, map[string]any{"type": contracts.StorageProbeRelayOpenType, "relay_id": "relay-1"})
	const rounds = 200
	var group sync.WaitGroup
	for worker := range 4 {
		group.Add(3)
		go func() {
			defer group.Done()
			for round := range rounds {
				control.families.set(FamilyStorageProbeRelay, (round+worker)%2 == 0)
				control.families.set(FamilyTransfers, (round+worker)%3 != 0)
			}
		}()
		go func() {
			defer group.Done()
			for range rounds {
				_ = router.dispatch(ctx, contracts.StorageProbeRelayDataType, data)
				_ = router.dispatch(ctx, contracts.StorageProbeRelayOpenType, open)
			}
		}()
		go func() {
			defer group.Done()
			for range rounds {
				_ = control.CapabilityManifest(time.Now())
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-control.families.changed():
			}
		}
	}()
	group.Wait()
	close(done)
	if forwarded := plane.count(contracts.StorageProbeRelayDataType); forwarded != 4*rounds {
		t.Fatalf("data frames handled=%d want %d: a follow-up was dropped by a detach", forwarded, 4*rounds)
	}
	control.families.set(FamilyStorageProbeRelay, false)
	control.families.set(FamilyTransfers, true)
	capabilities := control.CapabilityManifest(time.Now()).Capabilities
	if slices.Contains(capabilities, contracts.StorageProbeRelayCapability) || !slices.Contains(capabilities, contracts.TransferMultipartCapability) {
		t.Fatalf("final state not advertised: %v", capabilities)
	}
}

func TestBeamCoreConnectorFamiliesAPI(t *testing.T) {
	legacy, err := NewBeamCoreConnector(NATSConfig{URL: "nats://127.0.0.1:1", TaskSubject: "tasks", Stream: "TASKS",
		Durable: "orchestrator"})
	if err != nil {
		t.Fatal(err)
	}
	legacy.AttachPlane(newTransferPlane(true))
	if err := legacy.DetachFamily(FamilyTransfers); err == nil {
		t.Fatal("a family was detached on a connector without a control session")
	}
	for _, status := range legacy.Families() {
		if status.Configured || status.Attached {
			t.Fatalf("a JetStream-only connector reports %+v", status)
		}
	}
	connector, err := NewBeamCoreConnector(NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1",
		GatewayURL: "http://gateway.test"})
	if err != nil {
		t.Fatal(err)
	}
	connector.AttachPlane(newTransferPlane(true))
	if err := connector.DetachFamily(FamilyStorageProbeRelay); err != nil {
		t.Fatal(err)
	}
	if err := connector.DetachFamily(FamilyRoomTransfers); err == nil {
		t.Fatal("a family that is not configured was detached")
	}
	if err := connector.AttachFamily("bogus"); err == nil {
		t.Fatal("an unknown family was attached")
	}
	statuses := map[ControlFamily]ControlFamilyStatus{}
	for _, status := range connector.Families() {
		statuses[status.Family] = status
	}
	if len(statuses) != len(ControlFamilies()) {
		t.Fatalf("families=%v", connector.Families())
	}
	if status := statuses[FamilyStorageProbeRelay]; !status.Configured || status.Attached {
		t.Fatalf("relay family=%+v want configured and detached", status)
	}
	if status := statuses[FamilyTransfers]; !status.Configured || !status.Attached {
		t.Fatalf("transfer family=%+v want configured and attached", status)
	}
	if status := statuses[FamilyMedia]; status.Configured || status.Attached {
		t.Fatalf("media family=%+v want not configured", status)
	}
	if err := connector.AttachFamily(FamilyStorageProbeRelay); err != nil || !connector.families.attached(FamilyStorageProbeRelay) {
		t.Fatalf("attach error=%v", err)
	}
}
