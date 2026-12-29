package runs

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type runReceiptBatch struct {
	key    string
	runID  string
	round  int64
	period uint64
	since  time.Time
	order  []string
	seats  map[string][]runseat.BookedReceipt

	holders map[string]runSeat

	firstEvent map[string]int64
	events     map[string]int64
}

func (batch *runReceiptBatch) copyLocked() *runReceiptBatch {
	copied := *batch
	copied.order = slices.Clone(batch.order)
	copied.seats = make(map[string][]runseat.BookedReceipt, len(batch.seats))
	for seatID, receipts := range batch.seats {
		copied.seats[seatID] = slices.Clone(receipts)
	}
	copied.holders = maps.Clone(batch.holders)
	copied.firstEvent = maps.Clone(batch.firstEvent)
	copied.events = maps.Clone(batch.events)
	return &copied
}

func (batch *runReceiptBatch) receipts() []runseat.BookedReceipt {
	var receipts []runseat.BookedReceipt
	for _, seatID := range batch.order {
		receipts = append(receipts, batch.seats[seatID]...)
	}
	return receipts
}

func (r *RunConnector) takeStreamReceipts(seat runSeat, event *runseat.StreamReceiptsEvent) {
	if event == nil || (event.Round < 1) == (event.Period == 0) || event.Period%runstream.PeriodSeconds != 0 {
		return
	}
	signed := make([]runseat.BookedReceipt, 0, len(event.Receipts))
	for _, booked := range event.Receipts {
		receipt := booked.Receipt
		side := receipt.ToSeat
		if booked.Out {
			side = receipt.FromSeat
		}
		r.mu.Lock()
		keys := r.laneKeys[seat.runID]
		fromKey, fromKnown := keys[receipt.FromSeat]
		toKey, toKnown := keys[receipt.ToSeat]
		r.mu.Unlock()
		switch {
		case event.Period > 0 && receipt.Period != event.Period:
			log.Printf("seat %s: a receipt of %s %s→%s of period %d reported for period %d; dropped", seat.seatID, receipt.Lane, receipt.FromSeat, receipt.ToSeat, receipt.Period, event.Period)
			continue
		case side != seat.seatID || receipt.SigReceiver == nil:
			log.Printf("seat %s: a receipt of %s %s→%s is not its own; dropped", seat.seatID, receipt.Lane, receipt.FromSeat, receipt.ToSeat)
			continue
		case !fromKnown || !toKnown:
			log.Printf("seat %s: a receipt of %s %s→%s names a seat its seat_streams did not; dropped", seat.seatID, receipt.Lane, receipt.FromSeat, receipt.ToSeat)
			continue
		}
		if sender, receiver := runstream.VerifyReceipt(seat.runID, receipt, fromKey, toKey); !sender || !receiver {
			log.Printf("seat %s: a receipt of %s %s→%s is not countersigned by both hosts; dropped", seat.seatID, receipt.Lane, receipt.FromSeat, receipt.ToSeat)
			continue
		}
		signed = append(signed, booked)
	}
	if len(signed) == 0 {
		return
	}
	key := seat.runID + "|" + fmt.Sprint(event.Round)
	if event.Period > 0 {
		key = seat.runID + "|p" + fmt.Sprint(event.Period)
	}
	r.mu.Lock()
	batch := r.receiptBatches[key]
	if batch == nil {
		batch = &runReceiptBatch{key: key, runID: seat.runID, round: event.Round, period: event.Period, since: time.Now(),
			seats: map[string][]runseat.BookedReceipt{}, holders: map[string]runSeat{}}
		r.receiptBatches[key] = batch
	}
	if _, found := batch.seats[seat.seatID]; !found {
		batch.order = append(batch.order, seat.seatID)
	}
	if batch.events == nil {
		batch.events = map[string]int64{}
	}
	for _, booked := range signed {

		if !r.signedLocked(seat, receiptKey(booked)) &&
			!slices.ContainsFunc(batch.seats[seat.seatID], func(held runseat.BookedReceipt) bool { return sameBooking(held, booked) }) {
			batch.seats[seat.seatID] = append(batch.seats[seat.seatID], booked)
			batch.events[seat.seatID+"|"+receiptKey(booked)] = seat.eventSeq
		}
	}
	batch.holders[seat.seatID] = seat
	if batch.firstEvent == nil {
		batch.firstEvent = map[string]int64{}
	}
	if first := batch.firstEvent[seat.seatID]; seat.eventSeq > 0 && (first == 0 || seat.eventSeq < first) {
		batch.firstEvent[seat.seatID] = seat.eventSeq
	}
	r.mu.Unlock()
}

func (r *RunConnector) flushStreamReceipts(ctx context.Context) {
	type flush struct{ queued, batch *runReceiptBatch }
	now := time.Now()
	var due []flush
	r.mu.Lock()
	for _, batch := range r.receiptBatches {
		if now.Sub(batch.since) >= runReportWindow || len(batch.order) >= runcontrol.MaxBatchedReports {
			due = append(due, flush{queued: batch, batch: batch.copyLocked()})
		}
	}
	r.mu.Unlock()
	slices.SortFunc(due, func(a, b flush) int {
		return cmp.Or(strings.Compare(a.batch.runID, b.batch.runID), cmp.Compare(a.batch.round, b.batch.round), cmp.Compare(a.batch.period, b.batch.period))
	})
	for _, flushed := range due {
		r.authorStreamReceipts(ctx, flushed.queued, flushed.batch)
		r.mu.Lock()
		r.unqueueReceiptsLocked(flushed.queued, flushed.batch.receipts())
		r.mu.Unlock()
	}
}

func (r *RunConnector) unqueueReceiptsLocked(batch *runReceiptBatch, receipts []runseat.BookedReceipt) {
	for _, booked := range receipts {
		seatID := bookedSeat(booked)
		held, found := batch.seats[seatID]
		if !found {
			continue
		}
		if held = slices.DeleteFunc(held, func(queued runseat.BookedReceipt) bool { return sameBooking(queued, booked) }); len(held) > 0 {
			batch.seats[seatID] = held
			continue
		}
		delete(batch.seats, seatID)
		batch.order = slices.DeleteFunc(batch.order, func(ordered string) bool { return ordered == seatID })
	}
	if len(batch.seats) == 0 && r.receiptBatches[batch.key] == batch {
		delete(r.receiptBatches, batch.key)
	}
}

type receiptChunk struct {
	seats    []string
	rows     []runcontrol.StreamReceiptRow
	receipts []runseat.BookedReceipt
}

func (batch *runReceiptBatch) span() string {
	if batch.period > 0 {
		return "period " + runstream.PeriodOf(batch.period).StartedAt
	}
	return fmt.Sprintf("round %d", batch.round)
}

func (r *RunConnector) authorStreamReceipts(ctx context.Context, queued, batch *runReceiptBatch) {
	var chunks []receiptChunk
	current := receiptChunk{}
	size := 0
	for _, seatID := range batch.order {
		rows := receiptRows(seatID, batch.seats[seatID])
		bytes := len(batch.seats[seatID]) * receiptBytes
		if len(current.seats) > 0 && (len(current.seats) == runcontrol.MaxBatchedReports || len(current.rows)+len(rows) > runcontrol.MaxEntryItems ||
			size+bytes > runseat.MaxHeldBatchBytes) {
			chunks = append(chunks, current)
			current, size = receiptChunk{}, 0
		}
		current.seats = append(current.seats, seatID)
		current.rows = append(current.rows, rows...)
		current.receipts = append(current.receipts, batch.seats[seatID]...)
		size += bytes
	}
	if len(current.seats) > 0 {
		chunks = append(chunks, current)
	}
	for _, chunk := range chunks {
		for _, part := range splitRows(chunk) {
			r.authorReceiptChunk(ctx, queued, batch, part)
		}
	}
}

const receiptBytes = 640

func splitRows(chunk receiptChunk) []receiptChunk {
	if len(chunk.rows) <= runcontrol.MaxEntryItems && len(chunk.receipts)*receiptBytes <= runseat.MaxHeldBatchBytes {
		return []receiptChunk{chunk}
	}
	var parts []receiptChunk
	current := receiptChunk{}
	for _, row := range chunk.rows {
		var receipts []runseat.BookedReceipt
		for _, booked := range chunk.receipts {
			if rowKey(row.SeatID, booked) == rowKeyOf(row) && bookedSeat(booked) == row.SeatID {
				receipts = append(receipts, booked)
			}
		}
		if len(current.rows) > 0 && (len(current.rows) == runcontrol.MaxEntryItems || (len(current.receipts)+len(receipts))*receiptBytes > runseat.MaxHeldBatchBytes) {
			parts = append(parts, current)
			current = receiptChunk{}
		}
		if !slices.Contains(current.seats, row.SeatID) {
			current.seats = append(current.seats, row.SeatID)
		}
		current.rows = append(current.rows, row)
		current.receipts = append(current.receipts, receipts...)
	}
	if len(current.rows) > 0 {
		parts = append(parts, current)
	}
	return parts
}

func bookedSeat(booked runseat.BookedReceipt) string {
	if booked.Out {
		return booked.Receipt.FromSeat
	}
	return booked.Receipt.ToSeat
}

func (r *RunConnector) authorReceiptChunk(ctx context.Context, queued, batch *runReceiptBatch, chunk receiptChunk) {
	runID := batch.runID
	author := batch.holders[chunk.seats[0]]
	r.mu.Lock()
	for _, seatID := range chunk.seats {
		if _, live := r.liveSeat(runID, seatID); live {
			author = batch.holders[seatID]
			break
		}
	}
	r.mu.Unlock()
	if author.start == nil {
		log.Printf("run %s: stream receipts of %s dropped: their seat %s never started here", runID, batch.span(), author.seatID)
		return
	}

	rows := slices.Clone(chunk.rows)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].SeatID == author.seatID && rows[j].SeatID != author.seatID })
	receipts := make([]runstream.Receipt, 0, len(chunk.receipts))
	seen := map[string]bool{}
	for _, booked := range chunk.receipts {

		key := booked.Receipt.StreamID + "\n" + fmt.Sprint(booked.Receipt.Seq[0])
		if !seen[key] {
			seen[key] = true
			receipts = append(receipts, booked.Receipt)
		}
	}
	runstream.SortReceipts(receipts)
	receiptBatch := runstream.ReceiptBatch{RunID: runID, SeatID: author.seatID, Receipts: receipts}
	payload := runcontrol.StreamReceipts{SeatID: author.seatID, Lanes: rows}
	span := fmt.Sprint(batch.round)
	if batch.period > 0 {
		period := runstream.PeriodOf(batch.period)
		receiptBatch.Period = &period
		payload.Period = &runcontrol.ReceiptsPeriod{StartedAt: period.StartedAt, Seconds: int64(period.Seconds)}
		span = "p" + fmt.Sprint(batch.period)
	} else {
		round, roundNumber := batch.round, uint64(batch.round)
		receiptBatch.Round, payload.Round = &roundNumber, &round
	}
	encoded, err := runstream.EncodeReceiptBatch(receiptBatch)
	if err != nil {
		log.Printf("run %s: stream receipts of %s: %v", runID, batch.span(), err)
		return
	}
	root, err := runstream.ReceiptBatchRoot(receipts)
	if err != nil {
		log.Printf("run %s: stream receipts of %s: %v", runID, batch.span(), err)
		return
	}
	artifact := runstream.ReceiptBatchArtifact(encoded)
	payload.Batch = runcontrol.ReceiptsBatch{MerkleRoot: root, Artifact: runcontrol.ArtifactDigest{SHA256: artifact.SHA256,
		SizeBytes: artifact.SizeBytes, MediaType: artifact.MediaType}}

	discriminator := fmt.Sprintf("receipts:%s:%d:%s", span, time.Now().UnixNano(), strings.Join(chunk.seats, ","))
	if err := r.signEntry(author, runcontrol.EntryStreamReceipts, discriminator, payload, func() {
		r.receiptsSignedLocked(queued, batch, chunk.receipts)
	}); err != nil {
		log.Printf("run %s: stream.receipts of %s: %v", runID, batch.span(), err)
		return
	}

	hold := runseat.Message{Type: runseat.MessageHoldArtifact, HoldArtifact: &runseat.HoldArtifact{
		SHA256: artifact.SHA256, MediaType: artifact.MediaType, Data: base64.StdEncoding.EncodeToString(encoded)}}
	r.forward(ctx, runID, author.seatID, hold)
	for _, seatID := range auditedSenders(rows, batch.holders) {
		if seatID != author.seatID {
			r.forward(ctx, runID, seatID, hold)
		}
	}
}

func receiptRows(seatID string, booked []runseat.BookedReceipt) []runcontrol.StreamReceiptRow {
	sorted := slices.Clone(booked)
	sort.SliceStable(sorted, func(i, j int) bool { return batchBefore(sorted[i].Receipt, sorted[j].Receipt) })
	rows := map[string]*runcontrol.StreamReceiptRow{}
	var order []string
	for _, entry := range sorted {
		key := rowKey(seatID, entry)
		row := rows[key]
		if row == nil {
			peer, dir := entry.Receipt.FromSeat, runcontrol.StreamDirIn
			if entry.Out {
				peer, dir = entry.Receipt.ToSeat, runcontrol.StreamDirOut
			}
			row = &runcontrol.StreamReceiptRow{SeatID: seatID, Lane: entry.Receipt.Lane, Peer: peer, Dir: dir}
			rows[key] = row
			order = append(order, key)
		}
		receipt := entry.Receipt
		row.Frames += int64(receipt.Frames)
		row.Bytes += int64(receipt.Bytes)
		row.Units += int64(receipt.Units)
		row.Lost += int64(receipt.Seq[1]-receipt.Seq[0]+1) - int64(receipt.Frames)
		row.ChainHead = receipt.ChainHead
	}
	sort.Strings(order)
	result := make([]runcontrol.StreamReceiptRow, 0, len(order))
	for _, key := range order {
		result = append(result, *rows[key])
	}
	return result
}

func rowKey(seatID string, entry runseat.BookedReceipt) string {
	peer, dir := entry.Receipt.FromSeat, runcontrol.StreamDirIn
	if entry.Out {
		peer, dir = entry.Receipt.ToSeat, runcontrol.StreamDirOut
	}
	return entry.Receipt.Lane + "\n" + peer + "\n" + dir + "\n" + seatID
}

func rowKeyOf(row runcontrol.StreamReceiptRow) string {
	return row.Lane + "\n" + row.Peer + "\n" + row.Dir + "\n" + row.SeatID
}

func batchBefore(a, b runstream.Receipt) bool {
	for _, pair := range [][2]string{{a.Lane, b.Lane}, {a.FromSeat, b.FromSeat}, {a.ToSeat, b.ToSeat}, {a.StreamID, b.StreamID}} {
		if pair[0] != pair[1] {
			return pair[0] < pair[1]
		}
	}
	return a.Seq[0] < b.Seq[0]
}

func sameBooking(a, b runseat.BookedReceipt) bool {
	return a.Out == b.Out && a.Receipt.StreamID == b.Receipt.StreamID && a.Receipt.Seq == b.Receipt.Seq &&
		a.Receipt.FromSeat == b.Receipt.FromSeat && a.Receipt.ToSeat == b.Receipt.ToSeat && a.Receipt.Lane == b.Receipt.Lane
}
