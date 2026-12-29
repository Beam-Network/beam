package runs

import (
	"fmt"

	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func reportKey(discriminator string) string { return "r:" + discriminator }

func receiptKey(booked runseat.BookedReceipt) string {
	receipt := booked.Receipt
	return fmt.Sprintf("s:%s|%s|%s>%s|%d-%d|%t", receipt.Lane, receipt.StreamID, receipt.FromSeat, receipt.ToSeat, receipt.Seq[0], receipt.Seq[1], booked.Out)
}

func (r *RunConnector) signedLocked(seat runSeat, key string) bool {
	current, ok := r.seats[runSeatKey(seat.runID, seat.seatID)]
	if !ok || current.attemptID != seat.attemptID {
		return false
	}
	_, signed := current.signedPast[key]
	return signed
}

func (r *RunConnector) noteSignedLocked(seat runSeat, key string, seq int64) {
	if r.store == nil || seq <= 0 {
		return
	}
	current, ok := r.seats[runSeatKey(seat.runID, seat.seatID)]
	if !ok || current.attemptID != seat.attemptID {
		return
	}
	if current.signedPast == nil {
		current.signedPast = map[string]int64{}
	}
	current.signedPast[key] = seq
}

func (r *RunConnector) reportsSignedLocked(batch *runReportBatch, reports []runReport) {
	for _, report := range reports {
		r.noteSignedLocked(report.seat, reportKey(report.discriminator), report.seat.eventSeq)
	}
	r.unqueueReportsLocked(batch, reports)
}

func (r *RunConnector) receiptsSignedLocked(queued, batch *runReceiptBatch, receipts []runseat.BookedReceipt) {
	for _, booked := range receipts {
		seatID := bookedSeat(booked)
		if holder, ok := batch.holders[seatID]; ok {
			r.noteSignedLocked(holder, receiptKey(booked), batch.events[seatID+"|"+receiptKey(booked)])
		}
	}
	r.unqueueReceiptsLocked(queued, receipts)
}

func trimSignedLocked(seat *runSeat, handled int64) map[string]int64 {
	for key, seq := range seat.signedPast {
		if seq <= handled {
			delete(seat.signedPast, key)
		}
	}
	if len(seat.signedPast) == 0 {
		return nil
	}
	kept := make(map[string]int64, len(seat.signedPast))
	for key, seq := range seat.signedPast {
		kept[key] = seq
	}
	return kept
}
