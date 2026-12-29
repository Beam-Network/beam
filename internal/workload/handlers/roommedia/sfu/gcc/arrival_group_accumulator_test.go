// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"reflect"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

func TestArrivalGroupAccumulator(t *testing.T) {
	triggerNewGroupElement := acknowledgment{
		Departure: time.Time{}.Add(time.Second),
		Arrival:   time.Time{}.Add(time.Second),
	}
	cases := []struct {
		name string
		log  []acknowledgment
		exp  []arrivalGroup
	}{
		{
			name: "emptyCreatesNoGroups",
			log:  []acknowledgment{},
			exp:  []arrivalGroup{},
		},
		{
			name: "createsSingleElementGroup",
			log: []acknowledgment{
				{
					Departure: time.Time{},
					Arrival:   time.Time{}.Add(time.Millisecond),
				},
				triggerNewGroupElement,
			},
			exp: []arrivalGroup{
				{
					arrival:   time.Time{}.Add(time.Millisecond),
					departure: time.Time{},
					sent:      time.Time{},
				},
			},
		},
		{
			name: "createsTwoElementGroup",
			log: []acknowledgment{
				{
					Arrival: time.Time{}.Add(15 * time.Millisecond),
				},
				{
					Departure: time.Time{}.Add(3 * time.Millisecond),
					Arrival:   time.Time{}.Add(20 * time.Millisecond),
				},
				triggerNewGroupElement,
			},
			exp: []arrivalGroup{{
				arrival:   time.Time{}.Add(20 * time.Millisecond),
				departure: time.Time{},
				sent:      time.Time{}.Add(3 * time.Millisecond),
			}},
		},
		{
			name: "createsTwoArrivalGroups",
			log: []acknowledgment{
				{
					Departure: time.Time{},
					Arrival:   time.Time{}.Add(15 * time.Millisecond),
				},
				{
					Departure: time.Time{}.Add(3 * time.Millisecond),
					Arrival:   time.Time{}.Add(20 * time.Millisecond),
				},
				{
					Departure: time.Time{}.Add(9 * time.Millisecond),
					Arrival:   time.Time{}.Add(30 * time.Millisecond),
				},
				triggerNewGroupElement,
			},
			exp: []arrivalGroup{
				{
					arrival:   time.Time{}.Add(20 * time.Millisecond),
					departure: time.Time{}.Add(0 * time.Millisecond),
					sent:      time.Time{}.Add(3 * time.Millisecond),
				},
				{
					arrival:   time.Time{}.Add(30 * time.Millisecond),
					departure: time.Time{}.Add(9 * time.Millisecond),
					sent:      time.Time{}.Add(9 * time.Millisecond),
				},
			},
		},
		{
			name: "ignoresOutOfOrderPackets",
			log: []acknowledgment{
				{
					Departure: time.Time{},
					Arrival:   time.Time{}.Add(15 * time.Millisecond),
				},
				{
					Departure: time.Time{}.Add(6 * time.Millisecond),
					Arrival:   time.Time{}.Add(34 * time.Millisecond),
				},
				{
					Departure: time.Time{}.Add(8 * time.Millisecond),
					Arrival:   time.Time{}.Add(30 * time.Millisecond),
				},
				triggerNewGroupElement,
			},
			exp: []arrivalGroup{
				{
					arrival:   time.Time{}.Add(15 * time.Millisecond),
					departure: time.Time{},
					sent:      time.Time{},
				},
				{
					arrival:   time.Time{}.Add(34 * time.Millisecond),
					departure: time.Time{}.Add(6 * time.Millisecond),
					sent:      time.Time{}.Add(6 * time.Millisecond),
				},
			},
		},
		{
			name: "newGroupBecauseOfInterDepartureTime",
			log: []acknowledgment{
				{
					SequenceNumber: 0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(4 * time.Millisecond),
				},
				{
					SequenceNumber: 1,
					Departure:      time.Time{}.Add(3 * time.Millisecond),
					Arrival:        time.Time{}.Add(4 * time.Millisecond),
				},
				{
					SequenceNumber: 2,
					Departure:      time.Time{}.Add(6 * time.Millisecond),
					Arrival:        time.Time{}.Add(10 * time.Millisecond),
				},
				{
					SequenceNumber: 3,
					Departure:      time.Time{}.Add(9 * time.Millisecond),
					Arrival:        time.Time{}.Add(10 * time.Millisecond),
				},
				triggerNewGroupElement,
			},
			exp: []arrivalGroup{
				{
					departure: time.Time{},
					sent:      time.Time{}.Add(3 * time.Millisecond),
					arrival:   time.Time{}.Add(4 * time.Millisecond),
				},
				{
					departure: time.Time{}.Add(6 * time.Millisecond),
					sent:      time.Time{}.Add(9 * time.Millisecond),
					arrival:   time.Time{}.Add(10 * time.Millisecond),
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			aga := newArrivalGroupAccumulator()
			in := make(chan []acknowledgment)
			out := make(chan arrivalGroup)
			go func() {
				defer close(out)
				aga.run(in, func(ag arrivalGroup) {
					out <- ag
				})
			}()
			go func() {
				in <- tc.log
				close(in)
			}()
			received := []arrivalGroup{}
			for g := range out {
				received = append(received, g)
			}
			if got, want := received, tc.exp; !reflect.DeepEqual(got, want) {
				t.Errorf("received = %v, want %v", got, want)
			}
		})
	}
}

func TestArrivalGroupAccumulator_ConstantArrival(t *testing.T) {
	start := time.Unix(1, 0)
	acks := make([]acknowledgment, 10000)
	for i := range acks {
		acks[i] = acknowledgment{
			Departure: start.Add(time.Duration(i) * time.Microsecond),
			Arrival:   start,
		}
	}
	last := []acknowledgment{{Departure: start.Add(time.Second), Arrival: start.Add(time.Second)}}
	var got arrivalGroup
	groups := 0
	allocations := testing.AllocsPerRun(1, func() {
		groups = 0
		in := make(chan []acknowledgment, 2)
		in <- acks
		in <- last
		close(in)
		newArrivalGroupAccumulator().run(in, func(group arrivalGroup) {
			got = group
			groups++
		})
	})
	if allocations > float64(4) {
		t.Errorf("allocations = %v, want at most %v", allocations, float64(4))
	}
	if got, want := groups, 1; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
	if got, want := got.departure, start; !reflect.DeepEqual(got, want) {
		t.Errorf("got.departure = %v, want %v", got, want)
	}
	if got, want := got.arrival, start; !reflect.DeepEqual(got, want) {
		t.Errorf("got.arrival = %v, want %v", got, want)
	}
}

func TestArrivalGroupAccumulatorTWCCRollover(t *testing.T) {
	adapter := newFeedbackAdapter()
	input := make(chan []acknowledgment, 3)
	for seq := range uint16(3) {
		header := &rtp.Header{}
		if err := header.SetExtension(1, []byte{0, byte(seq)}); err != nil {
			t.Errorf("header.SetExtension(1, []byte{0, byte(seq)}): %v", err)
		}
		departure := time.Time{}.Add(time.Duration(seq) * 64 * time.Millisecond)
		if err := adapter.onSent(departure, 1, header, 1200); err != nil {
			t.Errorf("adapter.onSent(departure, 1, header, 1200): %v", err)
		}
		acks, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			BaseSequenceNumber: seq, PacketStatusCount: 1,
			ReferenceTime: (uint32(seq) + 0xffffff) & 0xffffff,
			PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{
				PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 1,
			}},
			RecvDeltas: []*rtcp.RecvDelta{{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250}},
		})
		if err != nil {
			t.Errorf("%v", err)
		}
		input <- acks
	}
	close(input)
	var groups []arrivalGroup
	newArrivalGroupAccumulator().run(input, func(group arrivalGroup) { groups = append(groups, group) })
	if got, want := len(groups), 2; got != want {
		t.Errorf("len(groups) = %d, want %d", got, want)
	}
	if got, want := groups[1].arrival.Sub(groups[0].arrival), 64*time.Millisecond; !reflect.DeepEqual(got, want) {
		t.Errorf("groups[1].arrival.Sub(groups[0].arrival) = %v, want %v", got, want)
	}
}
