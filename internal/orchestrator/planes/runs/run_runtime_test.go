package runs

import (
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func TestRuntimeAnnouncedForServeAndLaneSeats(t *testing.T) {
	serve := &runcontrol.SeatOfferServe{Protocol: runcontrol.ServeProgramProtocol}
	streams := &runcontrol.SeatOfferStreams{}
	cases := []struct {
		name      string
		seat      runSeat
		protocol  string
		announced bool
	}{
		{"a lane seat's run-streams/v1", runSeat{offerStreams: streams}, runcontrol.RunStreamsProtocol, true},
		{"a serve seat's serve-sessions/v1", runSeat{serve: serve}, runcontrol.ServeSessionsProtocol, true},
		{"a lane seat's serve-sessions/v1", runSeat{offerStreams: streams}, runcontrol.ServeSessionsProtocol, false},
		{"a serve seat's run-streams/v1", runSeat{serve: serve}, runcontrol.RunStreamsProtocol, false},
		{"a task seat's run-streams/v1", runSeat{}, runcontrol.RunStreamsProtocol, false},
	}
	for _, test := range cases {
		seat := test.seat
		seat.runID, seat.seatID, seat.attemptID = "drun_rt", "seat_rt", "att_rt"

		seat.stopReason = "stopped"
		connector := &RunConnector{seats: map[string]*runSeat{runSeatKey("drun_rt", "seat_rt"): &seat}}
		connector.announceRuntime("drun_rt", "seat_rt", "att_rt", runcontrol.SeatEndpoint{Protocol: test.protocol, BaseURL: "https://w1:9472",
			TLSCertificateSHA256: "77", Host: "node_w1", ExpiresAt: "2026-11-15T12:00:00Z"})
		if (seat.endpoints[test.protocol] != nil) != test.announced {
			t.Fatalf("%s: announced %v, want %v", test.name, seat.endpoints[test.protocol] != nil, test.announced)
		}
	}

	seat := runSeat{runID: "drun_rt", seatID: "seat_rt", attemptID: "att_2", offerStreams: streams, stopReason: "stopped"}
	connector := &RunConnector{seats: map[string]*runSeat{runSeatKey("drun_rt", "seat_rt"): &seat}}
	connector.announceRuntime("drun_rt", "seat_rt", "att_1", runcontrol.SeatEndpoint{Protocol: runcontrol.RunStreamsProtocol})
	if len(seat.endpoints) > 0 {
		t.Fatal("an earlier attempt's endpoint was announced")
	}
}
