// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const hdrExtID = uint8(1)

func TestUnpackRunLengthChunk(t *testing.T) {
	cases := []struct {
		sentTLCC []uint16
		chunk    rtcp.RunLengthChunk
		deltas   []*rtcp.RecvDelta
		start    uint16

		acks    []acknowledgment
		refTime time.Time
		n       int
	}{
		{
			sentTLCC: []uint16{},
			chunk:    rtcp.RunLengthChunk{},
			deltas:   []*rtcp.RecvDelta{},
			start:    0,
			acks:     []acknowledgment{},
			refTime:  time.Time{},
			n:        0,
		},
		{
			sentTLCC: []uint16{0, 1, 2, 3, 4, 5},
			chunk: rtcp.RunLengthChunk{
				PacketStatusChunk:  nil,
				Type:               0,
				PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
				RunLength:          6,
			},
			deltas: []*rtcp.RecvDelta{
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
			},
			start: 0,
			//nolint:dupl
			acks: []acknowledgment{
				{
					SequenceNumber: 0,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 1,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 2,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 3,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 4,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 5,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
			},
			n:       6,
			refTime: time.Time{},
		},
		{
			sentTLCC: []uint16{65534, 65535, 0, 1, 2, 3},
			chunk: rtcp.RunLengthChunk{
				PacketStatusChunk:  nil,
				Type:               0,
				PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
				RunLength:          6,
			},
			deltas: []*rtcp.RecvDelta{
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
			},
			start: 65534,
			acks: []acknowledgment{
				{
					SequenceNumber: 65534,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(250 * time.Microsecond),
				},
				{
					SequenceNumber: 65535,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(500 * time.Microsecond),
				},
				{
					SequenceNumber: 0,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(750 * time.Microsecond),
				},
				{
					SequenceNumber: 1,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(1000 * time.Microsecond),
				},
				{
					SequenceNumber: 2,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(1250 * time.Microsecond),
				},
				{
					SequenceNumber: 3,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(1500 * time.Microsecond),
				},
			},
			n:       6,
			refTime: time.Time{}.Add(1500 * time.Microsecond),
		},
		{
			sentTLCC: []uint16{65534, 65535, 0, 1, 2, 3},
			chunk: rtcp.RunLengthChunk{
				PacketStatusChunk:  nil,
				Type:               0,
				PacketStatusSymbol: rtcp.TypeTCCPacketNotReceived,
				RunLength:          6,
			},
			deltas: []*rtcp.RecvDelta{},
			start:  65534,
			//nolint:dupl
			acks: []acknowledgment{
				{
					SequenceNumber: 65534,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 65535,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 0,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 1,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 2,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 3,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
			},
			n:       0,
			refTime: time.Time{},
		},
	}

	//nolint:dupl
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%v", i), func(t *testing.T) {
			fa := newFeedbackAdapter()

			headers := []*rtp.Header{}
			for i, nr := range tc.sentTLCC {
				headers = append(headers, &getPacketWithTransportCCExt(t, nr).Header)
				tc.acks[i].Size += headers[i].MarshalSize()
			}
			for _, h := range headers {
				if err := fa.onSent(time.Time{}, hdrExtID, h, 0); err != nil {
					t.Errorf("fa.onSent(time.Time{}, hdrExtID, h, 0): %v", err)
				}
			}

			n, refTime, _, acks, err := fa.unpackRunLengthChunk(tc.start, time.Time{}, &tc.chunk, tc.deltas, math.MaxUint16)
			if err != nil {
				t.Errorf("%v", err)
			}
			if got, want := len(acks), len(tc.acks); got != want {
				t.Errorf("len(acks) = %d, want %d", got, want)
			}
			if got, want := n, tc.n; !reflect.DeepEqual(got, want) {
				t.Errorf("n = %v, want %v", got, want)
			}
			if got, want := refTime, tc.refTime; !reflect.DeepEqual(got, want) {
				t.Errorf("refTime = %v, want %v", got, want)
			}

			for i, a := range acks {
				if got, want := a.SequenceNumber, tc.sentTLCC[i]; !reflect.DeepEqual(got, want) {
					t.Errorf("a.SequenceNumber = %v, want %v", got, want)
				}
			}
			if got, want := acks, tc.acks; !reflect.DeepEqual(got, want) {
				t.Errorf("acks = %v, want %v", got, want)
			}
		})
	}
}

func TestUnpackStatusVectorChunk(t *testing.T) {
	cases := []struct {
		sentTLCC []uint16
		chunk    rtcp.StatusVectorChunk
		deltas   []*rtcp.RecvDelta
		start    uint16

		acks    []acknowledgment
		n       int
		refTime time.Time
	}{
		{
			sentTLCC: []uint16{},
			chunk:    rtcp.StatusVectorChunk{},
			deltas:   []*rtcp.RecvDelta{},
			start:    0,
			acks:     []acknowledgment{},
			n:        0,
			refTime:  time.Time{},
		},
		{
			sentTLCC: []uint16{0, 1, 2, 3, 4, 5},
			chunk: rtcp.StatusVectorChunk{
				PacketStatusChunk: nil,
				Type:              0,
				SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
				SymbolList: []uint16{
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
				},
			},
			deltas: []*rtcp.RecvDelta{
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 0},
			},
			start: 0,
			//nolint:dupl
			acks: []acknowledgment{
				{
					SequenceNumber: 0,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 1,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 2,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 3,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 4,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 5,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
			},
			n:       6,
			refTime: time.Time{},
		},
		{
			sentTLCC: []uint16{65534, 65535, 0, 1, 2, 3},
			chunk: rtcp.StatusVectorChunk{
				PacketStatusChunk: nil,
				Type:              0,
				SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
				SymbolList: []uint16{
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketReceivedSmallDelta,
					rtcp.TypeTCCPacketNotReceived,
					rtcp.TypeTCCPacketReceivedSmallDelta,
				},
			},
			deltas: []*rtcp.RecvDelta{
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250},
			},
			start: 65534,
			acks: []acknowledgment{
				{
					SequenceNumber: 65534,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(250 * time.Microsecond),
				},
				{
					SequenceNumber: 65535,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(500 * time.Microsecond),
				},
				{
					SequenceNumber: 0,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(750 * time.Microsecond),
				},
				{
					SequenceNumber: 1,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(1000 * time.Microsecond),
				},
				{
					SequenceNumber: 2,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{},
				},
				{
					SequenceNumber: 3,
					Size:           0,
					Departure:      time.Time{},
					Arrival:        time.Time{}.Add(1250 * time.Microsecond),
				},
			},
			n:       5,
			refTime: time.Time{}.Add(1250 * time.Microsecond),
		},
	}

	//nolint:dupl
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%v", i), func(t *testing.T) {
			fa := newFeedbackAdapter()

			headers := []*rtp.Header{}
			for i, nr := range tc.sentTLCC {
				headers = append(headers, &getPacketWithTransportCCExt(t, nr).Header)
				tc.acks[i].Size += headers[i].MarshalSize()
			}
			for _, h := range headers {
				if err := fa.onSent(time.Time{}, hdrExtID, h, 0); err != nil {
					t.Errorf("fa.onSent(time.Time{}, hdrExtID, h, 0): %v", err)
				}
			}

			n, refTime, _, acks, err := fa.unpackStatusVectorChunk(tc.start, time.Time{}, &tc.chunk, tc.deltas, math.MaxUint16)
			if err != nil {
				t.Errorf("%v", err)
			}
			if got, want := len(acks), len(tc.acks); got != want {
				t.Errorf("len(acks) = %d, want %d", got, want)
			}
			if got, want := n, tc.n; !reflect.DeepEqual(got, want) {
				t.Errorf("n = %v, want %v", got, want)
			}
			if got, want := refTime, tc.refTime; !reflect.DeepEqual(got, want) {
				t.Errorf("refTime = %v, want %v", got, want)
			}

			for i, a := range acks {
				if got, want := a.SequenceNumber, tc.sentTLCC[i]; !reflect.DeepEqual(got, want) {
					t.Errorf("a.SequenceNumber = %v, want %v", got, want)
				}
			}
			if got, want := acks, tc.acks; !reflect.DeepEqual(got, want) {
				t.Errorf("acks = %v, want %v", got, want)
			}
		})
	}
}

func getPacketWithTransportCCExt(t *testing.T, sequenceNumber uint16) *rtp.Packet {
	t.Helper()

	pkt := rtp.Packet{
		Header:  rtp.Header{},
		Payload: []byte{},
	}
	ext := &rtp.TransportCCExtension{
		TransportSequence: sequenceNumber,
	}
	b, err := ext.Marshal()
	if err != nil {
		t.Errorf("%v", err)
	}
	if err := pkt.SetExtension(hdrExtID, b); err != nil {
		t.Errorf("pkt.SetExtension(hdrExtID, b): %v", err)
	}

	return &pkt
}

//nolint:maintidx,cyclop
func TestFeedbackAdapterTWCC(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		adapter := newFeedbackAdapter()
		result, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{})
		if err != nil {
			t.Errorf("%v", err)
		}
		if len(result) != 0 {
			t.Errorf("result = %v, want empty", result)
		}
	})

	t.Run("setsCorrectReceiveTime", func(t *testing.T) {
		t0 := time.Time{}
		adapter := newFeedbackAdapter()
		headers := []rtp.Header{}
		for i := range uint16(22) {
			pkt := getPacketWithTransportCCExt(t, i)
			headers = append(headers, pkt.Header)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}
		results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 0,
			PacketStatusCount:  22,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.StatusVectorChunk{
					PacketStatusChunk: nil,
					Type:              rtcp.TypeTCCStatusVectorChunk,
					SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedLargeDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
				&rtcp.StatusVectorChunk{
					PacketStatusChunk: nil,
					Type:              rtcp.TypeTCCStatusVectorChunk,
					SymbolSize:        rtcp.TypeTCCSymbolSizeOneBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
				&rtcp.RunLengthChunk{
					Type:               rtcp.TypeTCCRunLengthChunk,
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
					RunLength:          1,
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedLargeDelta,
					Delta: 100,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 12,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})

		if err != nil {
			t.Errorf("%v", err)
		}

		if len(results) == 0 {
			t.Errorf("results is empty")
		}
		if got, want := len(results), 22; got != want {
			t.Errorf("len(results) = %d, want %d", got, want)
		}

		if want := (acknowledgment{
			SequenceNumber: 0,
			Size:           headers[0].MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(4 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}

		if want := (acknowledgment{
			SequenceNumber: 1,
			Size:           headers[1].MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(104 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}

		for i := uint16(2); i < 7; i++ {
			if want := (acknowledgment{
				SequenceNumber: i,
				Size:           headers[i].MarshalSize() + 1200,
				Departure:      t0,
				Arrival:        time.Time{},
			}); !slices.Contains(results, want) {
				t.Errorf("results lacks %+v", want)
			}
		}

		if want := (acknowledgment{
			SequenceNumber: 7,
			Size:           headers[7].MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(116 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}

		for i := uint16(8); i < 21; i++ {
			if want := (acknowledgment{
				SequenceNumber: i,
				Size:           headers[i].MarshalSize() + 1200,
				Departure:      t0,
				Arrival:        time.Time{},
			}); !slices.Contains(results, want) {
				t.Errorf("results lacks %+v", want)
			}
		}

		if want := (acknowledgment{
			SequenceNumber: 21,
			Size:           headers[21].MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(120 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}
	})

	t.Run("doesNotCrashOnTooManyFeedbackReports", func(*testing.T) {
		adapter := newFeedbackAdapter()
		func() {
			_, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
				Header:             rtcp.Header{},
				SenderSSRC:         0,
				MediaSSRC:          0,
				BaseSequenceNumber: 0,
				PacketStatusCount:  0,
				ReferenceTime:      0,
				FbPktCount:         0,
				PacketChunks: []rtcp.PacketStatusChunk{
					&rtcp.StatusVectorChunk{
						PacketStatusChunk: nil,
						Type:              rtcp.TypeTCCStatusVectorChunk,
						SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
						SymbolList: []uint16{
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketNotReceived,
							rtcp.TypeTCCPacketNotReceived,
							rtcp.TypeTCCPacketNotReceived,
							rtcp.TypeTCCPacketNotReceived,
							rtcp.TypeTCCPacketNotReceived,
							rtcp.TypeTCCPacketNotReceived,
						},
					},
				},
				RecvDeltas: []*rtcp.RecvDelta{
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 4,
					},
				},
			})
			if err != nil {
				t.Errorf("%v", err)
			}
		}()
	})

	t.Run("worksOnSequenceNumberWrapAround", func(t *testing.T) {
		t0 := time.Time{}
		adapter := newFeedbackAdapter()
		pkt65535 := getPacketWithTransportCCExt(t, 65535)
		pkt0 := getPacketWithTransportCCExt(t, 0)
		if err := adapter.onSent(t0, hdrExtID, &pkt65535.Header, 1200); err != nil {
			t.Errorf("adapter.onSent(t0, hdrExtID, &pkt65535.Header, 1200): %v", err)
		}
		if err := adapter.onSent(t0, hdrExtID, &pkt0.Header, 1200); err != nil {
			t.Errorf("adapter.onSent(t0, hdrExtID, &pkt0.Header, 1200): %v", err)
		}

		results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 65535,
			PacketStatusCount:  2,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.StatusVectorChunk{
					PacketStatusChunk: nil,
					Type:              rtcp.TypeTCCStatusVectorChunk,
					SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})
		if err != nil {
			t.Errorf("%v", err)
		}

		if len(results) == 0 {
			t.Errorf("results is empty")
		}
		if got, want := len(results), 2; got != want {
			t.Errorf("len(results) = %d, want %d", got, want)
		}
		if want := (acknowledgment{
			SequenceNumber: 65535,
			Size:           pkt65535.Header.MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(4 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}
		if want := (acknowledgment{
			SequenceNumber: 0,
			Size:           pkt0.Header.MarshalSize() + 1200,
			Departure:      t0,
			Arrival:        t0.Add(8 * time.Microsecond),
		}); !slices.Contains(results, want) {
			t.Errorf("results lacks %+v", want)
		}
	})

	t.Run("ignoresPossiblyInFlightPackets", func(t *testing.T) {
		t0 := time.Time{}
		adapter := newFeedbackAdapter()
		headers := []rtp.Header{}
		for i := range uint16(8) {
			pkt := getPacketWithTransportCCExt(t, i)
			headers = append(headers, pkt.Header)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}

		results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 0,
			PacketStatusCount:  3,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.StatusVectorChunk{
					PacketStatusChunk: nil,
					Type:              rtcp.TypeTCCStatusVectorChunk,
					SymbolSize:        rtcp.TypeTCCSymbolSizeTwoBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})
		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(results), 3; got != want {
			t.Errorf("len(results) = %d, want %d", got, want)
		}
		for i := range uint16(3) {
			if want := (acknowledgment{
				SequenceNumber: i,
				Size:           headers[i].MarshalSize() + 1200,
				Departure:      t0,
				Arrival:        t0.Add(time.Duration((i + 1)) * 4 * time.Microsecond),
			}); !slices.Contains(results, want) {
				t.Errorf("results lacks %+v", want)
			}
		}
	})

	t.Run("runLengthChunk", func(t *testing.T) {
		adapter := newFeedbackAdapter()
		t0 := time.Time{}
		for i := range uint16(20) {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}
		packets, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 0,
			PacketStatusCount:  3,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.RunLengthChunk{
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
					RunLength:          3,
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})

		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(packets), 3; got != want {
			t.Errorf("len(packets) = %d, want %d", got, want)
		}
	})

	t.Run("statusVectorChunk", func(t *testing.T) {
		adapter := newFeedbackAdapter()
		t0 := time.Time{}
		for i := range uint16(20) {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}
		packets, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 0,
			PacketStatusCount:  3,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.StatusVectorChunk{
					SymbolSize: rtcp.TypeTCCSymbolSizeOneBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})

		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(packets), 3; got != want {
			t.Errorf("len(packets) = %d, want %d", got, want)
		}
	})

	t.Run("mixedRunLengthAndStatusVector", func(t *testing.T) {
		adapter := newFeedbackAdapter()

		t0 := time.Time{}
		for i := range uint16(20) {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}

		//nolint:dupl
		packets, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			Header:             rtcp.Header{},
			SenderSSRC:         0,
			MediaSSRC:          0,
			BaseSequenceNumber: 0,
			PacketStatusCount:  10,
			ReferenceTime:      0,
			FbPktCount:         0,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.StatusVectorChunk{
					SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketReceivedSmallDelta,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
				&rtcp.RunLengthChunk{
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
					RunLength:          3,
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
				{
					Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
					Delta: 4,
				},
			},
		})
		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(packets), 10; got != want {
			t.Errorf("len(packets) = %d, want %d", got, want)
		}
	})

	t.Run("ignoresChunksBeyondPacketStatusCount", func(t *testing.T) {
		t0 := time.Time{}
		adapter := newFeedbackAdapter()
		for i := range uint16(10) {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}

		results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			BaseSequenceNumber: 0,
			PacketStatusCount:  3,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.RunLengthChunk{
					Type:               rtcp.TypeTCCRunLengthChunk,
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
					RunLength:          3,
				},
				&rtcp.StatusVectorChunk{
					Type:       rtcp.TypeTCCStatusVectorChunk,
					SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit,
					SymbolList: []uint16{
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
						rtcp.TypeTCCPacketNotReceived,
					},
				},
			},
			RecvDeltas: []*rtcp.RecvDelta{
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 4},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 4},
				{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 4},
			},
		})
		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(results), 3; got != want {
			t.Errorf("len(results) = %d, want %d", got, want)
		}
		for _, r := range results {
			if r.Arrival.IsZero() {
				t.Errorf("packet %d must not be reported lost", r.SequenceNumber)
			}
		}
	})

	t.Run("skipsPacketsEvictedFromHistory", func(t *testing.T) {
		t0 := time.Time{}
		adapter := newFeedbackAdapter()
		for i := range uint16(feedbackHistoryPackets + 1) {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}

		results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
			BaseSequenceNumber: 0,
			PacketStatusCount:  feedbackHistoryPackets + 1,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.RunLengthChunk{
					Type:               rtcp.TypeTCCRunLengthChunk,
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
					RunLength:          feedbackHistoryPackets + 1,
				},
			},
			RecvDeltas: func() []*rtcp.RecvDelta {
				ret := make([]*rtcp.RecvDelta, feedbackHistoryPackets+1)
				for i := range ret {
					ret[i] = &rtcp.RecvDelta{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 4}
				}

				return ret
			}(),
		})
		if err != nil {
			t.Errorf("%v", err)
		}
		if got, want := len(results), feedbackHistoryPackets; got != want {
			t.Errorf("len(results) = %d, want %d", got, want)
		}
		if got, want := results[0].SequenceNumber, uint16(1); !reflect.DeepEqual(got, want) {
			t.Errorf("results[0].SequenceNumber = %v, want %v", got, want)
		}
		if results[0].Arrival.IsZero() {
			t.Errorf("results[0].Arrival.IsZero() is true")
		}
	})

	t.Run("skipsEvictedPacketWithoutDelta", func(t *testing.T) {
		for name, chunks := range map[string][]rtcp.PacketStatusChunk{
			"runLength": {
				&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedWithoutDelta, RunLength: 1},
				&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 1},
			},
			"statusVector": {&rtcp.StatusVectorChunk{
				SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit,
				SymbolList: []uint16{rtcp.TypeTCCPacketReceivedWithoutDelta, rtcp.TypeTCCPacketReceivedSmallDelta},
			}},
		} {
			t.Run(name, func(t *testing.T) {
				adapter := newFeedbackAdapter()
				pkt := getPacketWithTransportCCExt(t, 1)
				if err := adapter.onSent(time.Time{}, hdrExtID, &pkt.Header, 1200); err != nil {
					t.Errorf("adapter.onSent(time.Time{}, hdrExtID, &pkt.Header, 1200): %v", err)
				}
				results, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
					PacketStatusCount: 2,
					PacketChunks:      chunks,
					RecvDeltas:        []*rtcp.RecvDelta{{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250}},
				})
				if err != nil {
					t.Fatalf("%v", err)
				}
				if got, want := len(results), 1; got != want {
					t.Fatalf("len(results) = %d, want %d", got, want)
				}
				if got, want := results[0].SequenceNumber, uint16(1); !reflect.DeepEqual(got, want) {
					t.Errorf("results[0].SequenceNumber = %v, want %v", got, want)
				}
				if got, want := results[0].Arrival, (time.Time{}.Add(250 * time.Microsecond)); !reflect.DeepEqual(got, want) {
					t.Errorf("results[0].Arrival = %v, want %v", got, want)
				}
			})
		}
	})

	t.Run("doesNotcrashOnInvalidTWCCPacket", func(t *testing.T) {
		adapter := newFeedbackAdapter()

		t0 := time.Time{}
		for i := uint16(1008); i < 1030; i++ {
			pkt := getPacketWithTransportCCExt(t, i)
			if err := adapter.onSent(t0, hdrExtID, &pkt.Header, 1200); err != nil {
				t.Errorf("adapter.onSent(t0, hdrExtID, &pkt.Header, 1200): %v", err)
			}
		}

		//nolint:dupl
		func() {
			packets, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
				Header:             rtcp.Header{},
				SenderSSRC:         0,
				MediaSSRC:          0,
				BaseSequenceNumber: 1008,
				PacketStatusCount:  8,
				ReferenceTime:      278,
				FbPktCount:         170,
				PacketChunks: []rtcp.PacketStatusChunk{
					&rtcp.StatusVectorChunk{
						SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit,
						SymbolList: []uint16{
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketReceivedSmallDelta,
							rtcp.TypeTCCPacketNotReceived,
						},
					},
					&rtcp.RunLengthChunk{
						PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta,
						RunLength:          5632,
					},
				},
				RecvDeltas: []*rtcp.RecvDelta{
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 25000,
					},
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 0,
					},
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 29500,
					},
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 16750,
					},
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 23500,
					},
					{
						Type:  rtcp.TypeTCCPacketReceivedSmallDelta,
						Delta: 0,
					},
				},
			})
			if err == nil {
				t.Errorf("err is nil, want an error")
			}
			if len(packets) != 0 {
				t.Errorf("packets = %v, want empty", packets)
			}
		}()
	})
}

func TestFeedbackAdapterTWCC_SparseRun(t *testing.T) {
	for _, symbol := range []uint16{rtcp.TypeTCCPacketNotReceived, rtcp.TypeTCCPacketReceivedWithoutDelta} {
		adapter := newFeedbackAdapter()
		for _, seq := range []uint16{65534, 0, 197, 199, 200, 202} {
			adapter.history.add(acknowledgment{SequenceNumber: seq, Size: 100})
		}
		feedback := &rtcp.TransportLayerCC{
			BaseSequenceNumber: 65534, PacketStatusCount: 204, ReferenceTime: 1,
			PacketChunks: []rtcp.PacketStatusChunk{
				&rtcp.RunLengthChunk{PacketStatusSymbol: symbol, RunLength: 200},
				&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedLargeDelta, RunLength: 2},
				&rtcp.StatusVectorChunk{SymbolList: []uint16{
					rtcp.TypeTCCPacketReceivedWithoutDelta, rtcp.TypeTCCPacketReceivedSmallDelta, rtcp.TypeTCCPacketNotReceived,
				}},
			},
			RecvDeltas: []*rtcp.RecvDelta{{Delta: 1000}, {Delta: -250}, {Delta: 500}},
		}
		acks, err := adapter.onTransportCCFeedback(feedback)
		if err != nil {
			t.Fatalf("%v", err)
		}
		if got, want := acks, ([]acknowledgment{
			{SequenceNumber: 65534, Size: 100},
			{SequenceNumber: 0, Size: 100},
			{SequenceNumber: 197, Size: 100},
			{SequenceNumber: 199, Size: 100, Arrival: time.Time{}.Add(64*time.Millisecond + 750*time.Microsecond)},
			{SequenceNumber: 200, Size: 100},
		}); !reflect.DeepEqual(got, want) {
			t.Fatalf("acks = %v, want %v", got, want)
		}
	}
}

func TestFeedbackHistoryKeepsRecentSequenceNumbers(t *testing.T) {
	history := newFeedbackHistory()
	for seq := uint16(65000); seq != 300; seq++ {
		history.add(acknowledgment{SequenceNumber: seq, Size: int(seq)})
	}
	if history.count != feedbackHistoryPackets {
		t.Fatalf("count = %d, want %d", history.count, feedbackHistoryPackets)
	}
	for _, seq := range []uint16{300 - feedbackHistoryPackets - 1, 0, 65000, 65535} {
		if _, ok := history.get(seq); ok {
			t.Errorf("get(%d) found a packet replaced by a newer one", seq)
		}
	}
	for _, seq := range []uint16{300 - feedbackHistoryPackets, 256, 299} {
		if ack, ok := history.get(seq); !ok || ack.SequenceNumber != seq || ack.Size != int(seq) {
			t.Errorf("get(%d) = %v, %t, want the packet sent under it", seq, ack, ok)
		}
	}
	if _, ok := history.get(300); ok {
		t.Errorf("get(300) found a packet never sent")
	}
	history.add(acknowledgment{SequenceNumber: 299, Size: 1})
	if ack, _ := history.get(299); ack.Size != 1 || history.count != feedbackHistoryPackets {
		t.Errorf("a packet sent again under its number: get(299) = %v, count %d", ack, history.count)
	}
}

func BenchmarkFeedbackAdapterTWCCRunLength(b *testing.B) {
	for _, count := range []uint16{8191, 65535} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			adapter := newFeedbackAdapter()
			for seq := range uint16(250) {
				adapter.history.add(acknowledgment{SequenceNumber: seq})
			}
			feedback := &rtcp.TransportLayerCC{PacketStatusCount: count}
			for remaining := count; remaining > 0; {
				run := min(remaining, 8191)
				feedback.PacketChunks = append(feedback.PacketChunks, &rtcp.RunLengthChunk{RunLength: run})
				remaining -= run
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, _ = adapter.onTransportCCFeedback(feedback)
			}
		})
	}
}

func TestFeedbackAdapterTWCCReferenceRollover(t *testing.T) {
	for _, references := range [][]int64{
		{(1 << 24) - 2, (1 << 24) - 1, 1 << 24, (1 << 24) - 1, (1 << 24) + 1},
		{0, -1, 1},
	} {
		adapter := newFeedbackAdapter()
		for seq, reference := range references {
			packet := getPacketWithTransportCCExt(t, uint16(seq)) //nolint:gosec // Small test sequence.
			if err := adapter.onSent(time.Time{}, hdrExtID, &packet.Header, 1200); err != nil {
				t.Fatalf("adapter.onSent(time.Time{}, hdrExtID, &packet.Header, 1200): %v", err)
			}
			acks, err := adapter.onTransportCCFeedback(&rtcp.TransportLayerCC{
				BaseSequenceNumber: uint16(seq), //nolint:gosec // Small test sequence.
				PacketStatusCount:  1,
				ReferenceTime:      uint32(reference & 0xffffff), //nolint:gosec // Masked to 24 bits.
				PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{
					PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 1,
				}},
				RecvDeltas: []*rtcp.RecvDelta{{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: 250}},
			})
			if err != nil {
				t.Fatalf("%v", err)
			}
			if got, want := len(acks), 1; got != want {
				t.Fatalf("len(acks) = %d, want %d", got, want)
			}
			if got, want := acks[0].Arrival, (time.Time{}.Add(time.Duration(reference)*64*time.Millisecond + 250*time.Microsecond)); !reflect.DeepEqual(got, want) {
				t.Fatalf("acks[0].Arrival = %v, want %v", got, want)
			}
		}
	}
}
