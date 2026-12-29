// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"reflect"
	"testing"
	"time"
)

func TestArrivalGroup(t *testing.T) {
	cases := []struct {
		name     string
		acks     []acknowledgment
		expected arrivalGroup
	}{
		{
			name: "createsEmptyArrivalGroup",
			acks: []acknowledgment{},
			expected: arrivalGroup{
				arrival:   time.Time{},
				departure: time.Time{},
			},
		},
		{
			name: "createsArrivalGroupContainingSingleACK",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           0,
				Departure:      time.Time{},
				Arrival:        time.Time{},
			}},
			expected: arrivalGroup{
				arrival:   time.Time{},
				departure: time.Time{},
			},
		},
		{
			name: "setsTimesToLastACK",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           0,
				Departure:      time.Time{},
				Arrival:        time.Time{},
			}, {
				SequenceNumber: 0,
				Size:           0,
				Departure:      time.Time{}.Add(time.Second),
				Arrival:        time.Time{}.Add(time.Second),
			}},
			expected: arrivalGroup{
				arrival:   time.Time{}.Add(time.Second),
				departure: time.Time{},
				sent:      time.Time{}.Add(time.Second),
			},
		},
		{
			name: "a group's departure is its first packet's, its sent and arrival times its last packet's",
			acks: []acknowledgment{{
				SequenceNumber: 0,
				Size:           0,
				Departure:      time.Time{}.Add(27 * time.Millisecond),
				Arrival:        time.Time{},
			}, {
				SequenceNumber: 1,
				Size:           1,
				Departure:      time.Time{}.Add(32 * time.Millisecond),
				Arrival:        time.Time{}.Add(37 * time.Millisecond),
			}, {
				SequenceNumber: 2,
				Size:           2,
				Departure:      time.Time{}.Add(50 * time.Millisecond),
				Arrival:        time.Time{}.Add(56 * time.Millisecond),
			}},
			expected: arrivalGroup{
				arrival:   time.Time{}.Add(56 * time.Millisecond),
				departure: time.Time{}.Add(27 * time.Millisecond),
				sent:      time.Time{}.Add(50 * time.Millisecond),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ag := arrivalGroup{}
			for i, ack := range tc.acks {
				if i == 0 {
					ag = newArrivalGroup(ack)
				} else {
					ag.add(ack)
				}
			}
			if got, want := ag, tc.expected; !reflect.DeepEqual(got, want) {
				t.Errorf("ag = %v, want %v", got, want)
			}
		})
	}
}
