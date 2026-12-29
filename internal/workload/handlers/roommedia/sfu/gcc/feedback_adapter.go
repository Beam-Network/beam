// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

var (
	errMissingTWCCExtension = errors.New("missing transport layer cc header extension")
	errInvalidFeedback      = errors.New("invalid feedback")
)

type feedbackAdapter struct {
	lock                     sync.Mutex
	history                  *feedbackHistory
	referenceTime            int64
	referenceTimeInitialized bool
}

func newFeedbackAdapter() *feedbackAdapter {
	return &feedbackAdapter{history: newFeedbackHistory()}
}

func (f *feedbackAdapter) onSent(ts time.Time, extID uint8, header *rtp.Header, size int) error {
	var tccExt rtp.TransportCCExtension
	if err := tccExt.Unmarshal(header.GetExtension(extID)); err != nil {
		return errMissingTWCCExtension
	}

	f.lock.Lock()
	defer f.lock.Unlock()
	f.history.add(acknowledgment{
		SequenceNumber: tccExt.TransportSequence,
		Size:           header.MarshalSize() + size,
		Departure:      ts,
	})

	return nil
}

func (f *feedbackAdapter) unpackRunLengthChunk(
	start uint16, refTime time.Time, chunk *rtcp.RunLengthChunk, deltas []*rtcp.RecvDelta, maxStatuses uint16,
) (consumedDeltas int, nextRef time.Time, statusCount uint16, acks []acknowledgment, err error) {
	count := min(chunk.RunLength, maxStatuses)
	deltaIndex := 0
	acks = make([]acknowledgment, 0, min(int(count), feedbackHistoryPackets))
	if (chunk.PacketStatusSymbol == rtcp.TypeTCCPacketNotReceived ||
		chunk.PacketStatusSymbol == rtcp.TypeTCCPacketReceivedWithoutDelta) && int(count) > f.history.count {
		return 0, refTime, count, f.history.twccInRange(start, count), nil
	}

	end := start + count
	for sequenceNumber := start; sequenceNumber != end; sequenceNumber++ {
		var arrival time.Time
		if chunk.PacketStatusSymbol == rtcp.TypeTCCPacketReceivedSmallDelta ||
			chunk.PacketStatusSymbol == rtcp.TypeTCCPacketReceivedLargeDelta {
			if len(deltas)-1 < deltaIndex {
				return deltaIndex, refTime, count, acks, errInvalidFeedback
			}
			refTime = refTime.Add(time.Duration(deltas[deltaIndex].Delta) * time.Microsecond)
			arrival = refTime
			deltaIndex++
		}

		if ack, ok := f.history.get(sequenceNumber); ok {
			ack.Arrival = arrival
			acks = append(acks, ack)
		}
	}

	return deltaIndex, refTime, count, acks, nil
}

func (f *feedbackAdapter) unpackStatusVectorChunk(
	start uint16, refTime time.Time, chunk *rtcp.StatusVectorChunk, deltas []*rtcp.RecvDelta, maxStatuses uint16,
) (consumedDeltas int, nextRef time.Time, statusCount uint16, acks []acknowledgment, err error) {
	symbols := chunk.SymbolList[:min(len(chunk.SymbolList), int(maxStatuses))]
	deltaIndex := 0
	acks = make([]acknowledgment, 0, len(symbols))
	for i, symbol := range symbols {
		var arrival time.Time
		if symbol == rtcp.TypeTCCPacketReceivedSmallDelta || symbol == rtcp.TypeTCCPacketReceivedLargeDelta {
			if len(deltas)-1 < deltaIndex {
				return deltaIndex, refTime, uint16(len(symbols)), acks, errInvalidFeedback //nolint:gosec // G115
			}
			refTime = refTime.Add(time.Duration(deltas[deltaIndex].Delta) * time.Microsecond)
			arrival = refTime
			deltaIndex++
		}

		if ack, ok := f.history.get(start + uint16(i)); ok { //nolint:gosec // G115
			ack.Arrival = arrival
			acks = append(acks, ack)
		}
	}

	return deltaIndex, refTime, uint16(len(symbols)), acks, nil //nolint:gosec // G115
}

func (f *feedbackAdapter) onTransportCCFeedback(feedback *rtcp.TransportLayerCC) ([]acknowledgment, error) {
	f.lock.Lock()
	defer f.lock.Unlock()

	result := make([]acknowledgment, 0, min(int(feedback.PacketStatusCount), feedbackHistoryPackets))
	index := feedback.BaseSequenceNumber
	referenceTime := int64(feedback.ReferenceTime & 0xffffff)
	if f.referenceTimeInitialized {

		delta := (referenceTime-f.referenceTime+(1<<23))&0xffffff - (1 << 23)
		referenceTime = f.referenceTime + delta
	}
	refTime := time.Time{}.Add(time.Duration(referenceTime) * 64 * time.Millisecond)
	recvDeltas := feedback.RecvDeltas

	remaining := feedback.PacketStatusCount

	for _, chunk := range feedback.PacketChunks {
		if remaining == 0 {
			break
		}
		switch chunk := chunk.(type) {
		case *rtcp.RunLengthChunk:
			n, nextRefTime, statusCount, acks, err := f.unpackRunLengthChunk(index, refTime, chunk, recvDeltas, remaining)
			if err != nil {
				return nil, err
			}
			refTime = nextRefTime
			result = append(result, acks...)
			recvDeltas = recvDeltas[n:]
			index += statusCount
			remaining -= statusCount
		case *rtcp.StatusVectorChunk:
			n, nextRefTime, statusCount, acks, err := f.unpackStatusVectorChunk(index, refTime, chunk, recvDeltas, remaining)
			if err != nil {
				return nil, err
			}
			refTime = nextRefTime
			result = append(result, acks...)
			recvDeltas = recvDeltas[n:]
			index += statusCount
			remaining -= statusCount
		default:
			return nil, errInvalidFeedback
		}
	}

	if feedback.PacketStatusCount > 0 {
		f.referenceTime = referenceTime
		f.referenceTimeInitialized = true
	}

	return result, nil
}

const feedbackHistoryPackets = 256

type feedbackHistory struct {
	slots [feedbackHistoryPackets]historySlot
	count int
}

type historySlot struct {
	ack   acknowledgment
	valid bool
}

func newFeedbackHistory() *feedbackHistory {
	return &feedbackHistory{}
}

func (f *feedbackHistory) get(key uint16) (acknowledgment, bool) {
	slot := &f.slots[key%feedbackHistoryPackets]
	if slot.valid && slot.ack.SequenceNumber == key {
		return slot.ack, true
	}

	return acknowledgment{}, false
}

func (f *feedbackHistory) add(ack acknowledgment) {
	slot := &f.slots[ack.SequenceNumber%feedbackHistoryPackets]
	if !slot.valid {
		f.count++
	}
	slot.ack, slot.valid = ack, true
}

func (f *feedbackHistory) twccInRange(start, count uint16) []acknowledgment {
	acks := make([]acknowledgment, 0, min(int(count), f.count))
	for index := range f.slots {
		slot := &f.slots[index]
		if slot.valid && slot.ack.SequenceNumber-start < count {
			ack := slot.ack
			ack.Arrival = time.Time{}
			acks = append(acks, ack)
		}
	}
	slices.SortFunc(acks, func(a, b acknowledgment) int {
		return int(a.SequenceNumber-start) - int(b.SequenceNumber-start)
	})

	return acks
}
