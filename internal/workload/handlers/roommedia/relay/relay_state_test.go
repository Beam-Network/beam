package relay

import (
	"fmt"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/sfu"
)

func TestPendingUpstreamAppliesTrackState(t *testing.T) {
	factory, err := sfu.NewAPIFactory(sfu.Network{})
	if err != nil {
		t.Fatal(err)
	}
	session, err := sfu.NewSession(sfu.Options{SessionID: "msn_test", NodeID: "relay-1", Role: mediacontracts.RoleRelay, Factory: factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	relay := &Relay{opts: Options{Session: session, NodeID: "relay-1"}}
	active := &upstream{relay: relay, seenParticipants: map[string]bool{}, seenTracks: map[string]bool{}, trigger: make(chan struct{}, 1)}
	pending := &upstream{relay: relay, seenParticipants: map[string]bool{}, seenTracks: map[string]bool{}, trigger: make(chan struct{}, 1)}
	relay.active, relay.pending = active, pending

	pending.handleEvent([]byte(`{"type":"track_published","seq":1,"ts_ms":1,"track":{"track_id":"t_cam","participant_id":"p_1","kind":"video",` +
		`"source":"camera","codec":"vp8","muted":false,"layers":[]}}`))
	until := time.Now().Add(20 * time.Second).UnixMilli()
	pending.handleEvent([]byte(fmt.Sprintf(`{"type":"track_state","seq":2,"ts_ms":2,"track_id":"t_cam","participant_id":"p_1","state":"detached","grace_until_ms":%d}`, until)))
	info, ok := session.TrackInfo("t_cam")
	if !ok || !info.Detached() || info.GraceUntilMS == nil || *info.GraceUntilMS != until {
		t.Fatalf("track %+v (published %v): the pending upstream's track_state was dropped", info, ok)
	}

	pending.handleEvent([]byte(`{"type":"track_state","seq":3,"ts_ms":3,"track_id":"t_cam","participant_id":"p_1","state":"live","grace_until_ms":5}`))
	if info, _ := session.TrackInfo("t_cam"); !info.Detached() {
		t.Fatal("an invalid track_state was applied")
	}
	pending.handleEvent([]byte(`{"type":"track_state","seq":4,"ts_ms":4,"track_id":"t_cam","participant_id":"p_1","state":"live","grace_until_ms":null}`))
	if info, _ := session.TrackInfo("t_cam"); info.Detached() || info.GraceUntilMS != nil {
		t.Fatalf("track %+v still detached", info)
	}
}
