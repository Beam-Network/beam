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

func TestRateCalculator(t *testing.T) {
	t0 := time.Now()
	cases := []struct {
		name     string
		acks     []acknowledgment
		expected []int
	}{
		{
			name:     "emptyCreatesNoRate",
			acks:     []acknowledgment{},
			expected: []int{},
		},
		{
			name: "ignoresZeroArrivalTimes",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           0,
				Departure:      time.Time{},
				Arrival:        time.Time{},
			}},
			expected: []int{},
		},
		{
			name: "singleAckCreatesRate",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           1000,
				Departure:      time.Time{},
				Arrival:        t0,
			}},
			expected: []int{8000},
		},
		{
			name: "twoAcksCalculateCorrectRates",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           125,
				Departure:      time.Time{},
				Arrival:        t0,
			}, {
				SequenceNumber: 0,
				Size:           125,
				Departure:      time.Time{},
				Arrival:        t0.Add(100 * time.Millisecond),
			}},
			expected: []int{1000, 20_000},
		},
		{
			name: "steadyACKsCalculateCorrectRates",
			acks: getACKStream(10, 1200, 100*time.Millisecond),
			expected: []int{
				9_600,
				192_000,
				144_000,
				128_000,
				120_000,
				115_200,
				115_200,
				115_200,
				115_200,
				115_200,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := newRateCalculator(500 * time.Millisecond)
			in := make(chan []acknowledgment)
			out := make(chan int)
			onRateUpdate := func(rate int) {
				out <- rate
			}
			go func() {
				defer close(out)
				rc.run(in, onRateUpdate)
			}()
			go func() {
				in <- tc.acks
				close(in)
			}()

			received := []int{}
			for r := range out {
				received = append(received, r)
			}
			if got, want := received, tc.expected; !reflect.DeepEqual(got, want) {
				t.Errorf("received = %v, want %v", got, want)
			}
		})
	}
}

func getACKStream(length int, size int, interval time.Duration) []acknowledgment {
	res := []acknowledgment{}
	t0 := time.Now()
	for range length {
		res = append(res, acknowledgment{
			Size:    size,
			Arrival: t0,
		})
		t0 = t0.Add(interval)
	}

	return res
}

func TestRateCalculator_ConstantArrival(t *testing.T) {
	start := time.Unix(1, 0)
	acks := make([]acknowledgment, 10000)
	for i := range acks {
		acks[i] = acknowledgment{Arrival: start, Size: 100}
	}
	last := []acknowledgment{{Arrival: start.Add(100 * time.Millisecond), Size: 100}}
	var rate int
	allocations := testing.AllocsPerRun(1, func() {
		in := make(chan []acknowledgment, 2)
		in <- acks
		in <- last
		close(in)
		newRateCalculator(time.Second).run(in, func(next int) {
			rate = next
		})
	})
	if allocations > float64(4) {
		t.Errorf("allocations = %v, want at most %v", allocations, float64(4))
	}
	if got, want := rate, 4_000_000; !reflect.DeepEqual(got, want) {
		t.Errorf("rate = %v, want %v", got, want)
	}
}

func TestRateCalculator_History(t *testing.T) {
	start := time.Unix(1, 0)
	history := rateHistory{}
	for i := range 2 * maxRateHistoryPackets {
		if !(history.add(acknowledgment{
			Arrival: start.Add(time.Duration(i) * time.Microsecond), Size: i + 1,
		}, 500*time.Millisecond)) {
			t.Errorf("history.add(acknowledgment{ Arrival: start.Add(time.Duration(i) * time.Microsecond), Size: i + 1, }, 500*time.Millisecond) is false")
		}
	}
	if got, want := history.count, maxRateHistoryPackets; !reflect.DeepEqual(got, want) {
		t.Errorf("history.count = %v, want %v", got, want)
	}
	if got, want := history.sum, 375250; !reflect.DeepEqual(got, want) {
		t.Errorf("history.sum = %v, want %v", got, want)
	}
	if got, want := history.samples[history.start].arrival, start.Add(500*time.Microsecond); !reflect.DeepEqual(got, want) {
		t.Errorf("history.samples[history.start].arrival = %v, want %v", got, want)
	}
	if history.add(acknowledgment{Arrival: start, Size: 100}, 500*time.Millisecond) {
		t.Errorf("history.add(acknowledgment{Arrival: start, Size: 100}, 500*time.Millisecond) is true")
	}
	if got, want := history.sum, 375250; !reflect.DeepEqual(got, want) {
		t.Errorf("history.sum = %v, want %v", got, want)
	}
	if !(history.add(acknowledgment{Arrival: start.Add(750500 * time.Nanosecond), Size: 100}, 500*time.Millisecond)) {
		t.Errorf("history.add(acknowledgment{Arrival: start.Add(750500 * time.Nanosecond), Size: 100}, 500*time.Millisecond) is false")
	}
	if got, want := history.count, maxRateHistoryPackets; !reflect.DeepEqual(got, want) {
		t.Errorf("history.count = %v, want %v", got, want)
	}
	if got, want := history.sum, 374849; !reflect.DeepEqual(got, want) {
		t.Errorf("history.sum = %v, want %v", got, want)
	}
	for i := 1; i < history.count; i++ {
		previous := history.samples[(history.start+i-1)%len(history.samples)].arrival
		current := history.samples[(history.start+i)%len(history.samples)].arrival
		if current.Before(previous) {
			t.Errorf("current.Before(previous) is true")
		}
	}
	if !(history.add(acknowledgment{Arrival: start.Add(time.Second), Size: 100}, 500*time.Millisecond)) {
		t.Errorf("history.add(acknowledgment{Arrival: start.Add(time.Second), Size: 100}, 500*time.Millisecond) is false")
	}
	if got, want := history.count, 1; !reflect.DeepEqual(got, want) {
		t.Errorf("history.count = %v, want %v", got, want)
	}
	if got, want := history.sum, 100; !reflect.DeepEqual(got, want) {
		t.Errorf("history.sum = %v, want %v", got, want)
	}
}

func TestRateCalculator_TWCCArrivalOrder(t *testing.T) {
	for _, test := range []struct {
		name       string
		references []uint32
		deltas     [][]int64
		expected   []int
	}{
		{
			name:       "negative delta",
			references: []uint32{1},
			deltas:     [][]int64{{0, 2000, -1000, 2000}},
			expected:   []int{800, 800000, 1200000, 1066666},
		},
		{
			name:       "reordered batches",
			references: []uint32{1, 1},
			deltas:     [][]int64{{0, 2000}, {1000, 2000}},
			expected:   []int{800, 800000, 1200000, 1066666},
		},
		{
			name:       "reference rollover",
			references: []uint32{0xffffff, 0},
			deltas:     [][]int64{{1000, 1000}, {1000, 1000}},
			expected:   []int{800, 1600000, 1600000},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := make(chan []acknowledgment, len(test.references))
			for i, reference := range test.references {
				in <- rateTestTWCCAcks(t, reference, test.deltas[i])
			}
			close(in)
			var rates []int
			newRateCalculator(500*time.Millisecond).run(in, func(rate int) {
				rates = append(rates, rate)
			})
			if got, want := rates, test.expected; !reflect.DeepEqual(got, want) {
				t.Errorf("rates = %v, want %v", got, want)
			}
		})
	}
}

func rateTestTWCCAcks(t *testing.T, reference uint32, deltas []int64) []acknowledgment {
	t.Helper()

	adapter := newFeedbackAdapter()
	feedback := &rtcp.TransportLayerCC{ReferenceTime: reference}
	for i, delta := range deltas {
		header := &rtp.Header{}
		extension := rtp.TransportCCExtension{TransportSequence: uint16(i)} //nolint:gosec // test inputs contain at most four packets
		data, err := extension.Marshal()
		if err != nil {
			t.Fatalf("%v", err)
		}
		if err := header.SetExtension(1, data); err != nil {
			t.Fatalf("header.SetExtension(1, data): %v", err)
		}
		if err := adapter.onSent(time.Unix(1, 0), 1, header, 100-header.MarshalSize()); err != nil {
			t.Fatalf("adapter.onSent(time.Unix(1, 0), 1, header, 100-header.MarshalSize()): %v", err)
		}
		feedback.RecvDeltas = append(feedback.RecvDeltas, &rtcp.RecvDelta{
			Type: rtcp.TypeTCCPacketReceivedLargeDelta, Delta: delta,
		})
		feedback.PacketStatusCount++
	}
	feedback.PacketChunks = []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{
		PacketStatusSymbol: rtcp.TypeTCCPacketReceivedLargeDelta,
		RunLength:          feedback.PacketStatusCount,
	}}
	acks, err := adapter.onTransportCCFeedback(feedback)
	if err != nil {
		t.Fatalf("%v", err)
	}

	return acks
}
