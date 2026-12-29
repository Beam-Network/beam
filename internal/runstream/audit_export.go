package runstream

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
)

type auditStream struct {
	to       string
	first    uint64
	items    []chainItem
	retained int
	lost     [][2]uint64
}

type chainItem struct {
	header []byte
	digest [32]byte
	prev   [32]byte
}

const maxAuditLostRanges = 4096

func (r *retention) chain(stream [16]byte, to string, sent Sent, keep bool) {
	log := r.streams[stream]
	if log == nil {
		if !keep {
			return
		}
		log = &auditStream{to: to}
		r.streams[stream] = log
	}
	if !keep && log.retained == 0 {
		return
	}
	if len(log.items) == 0 || log.first+uint64(len(log.items)) != sent.Seq {
		log.first, log.items = sent.Seq, nil
	}
	log.items = append(log.items, chainItem{header: sent.Header, digest: sent.PayloadSHA256, prev: sent.PrevHead})
	if keep {
		log.retained++
	}
}

func (r *retention) forgetChain(frame *keptFrame, trim bool) {
	log := r.streams[frame.stream]
	if log == nil {
		return
	}
	log.retained--
	switch {
	case log.retained <= 0:
		log.retained, log.items = 0, nil
	case trim && frame.seq >= log.first:
		drop := min(frame.seq-log.first+1, uint64(len(log.items)))
		log.items = log.items[drop:]
		log.first += drop
	}
	if len(log.items) == 0 && len(log.lost) == 0 {
		delete(r.streams, frame.stream)
	}
}

func (r *retention) lostRange(stream [16]byte, to string, seq [2]uint64) {
	if r.streams == nil {
		return
	}
	log := r.streams[stream]
	if log == nil {
		log = &auditStream{to: to}
		r.streams[stream] = log
	}
	log.lost = append(log.lost, seq)
	if len(log.lost) > maxAuditLostRanges {
		log.lost = log.lost[len(log.lost)-maxAuditLostRanges:]
	}
}

func (log *auditStream) lostWithin(span [2]uint64) [][2]uint64 {
	within := [][2]uint64{}
	if log == nil {
		return within
	}
	for _, lost := range log.lost {
		if lost[1] < span[0] || lost[0] > span[1] {
			continue
		}
		within = append(within, [2]uint64{max(lost[0], span[0]), min(lost[1], span[1])})
	}
	slices.SortFunc(within, func(a, b [2]uint64) int {
		switch {
		case a[0] < b[0]:
			return -1
		case a[0] > b[0]:
			return 1
		}
		return 0
	})
	return within
}

type AuditExportRequest struct {
	SeatID    string
	Lane      string
	To        string
	Receipts  uint64
	Batch     ReceiptBatch
	Positions []uint64
}

type exportedFrame struct {
	position uint64
	ref      AuditFrameRef
	stream   [16]byte
	payload  []byte
	items    []chainItem
}

func (l *Lanes) ExportAudit(request AuditExportRequest, w io.Writer) ([]AuditFrame, error) {
	if len(request.Positions) == 0 || len(request.Positions) > MaxAuditFrames {
		return nil, fmt.Errorf("runstream: an audit draws 1 to %d positions", MaxAuditFrames)
	}
	tree, err := newReceiptTree(request.Batch.Receipts)
	if err != nil {
		return nil, err
	}
	var receipts []AuditReceipt
	for index, receipt := range request.Batch.Receipts {
		if receipt.Lane == request.Lane && receipt.FromSeat == request.SeatID && receipt.ToSeat == request.To {
			receipt.Type = TypeReceipt
			receipts = append(receipts, AuditReceipt{Receipt: receipt, Index: index, Path: tree.path(index)})
		}
	}
	if len(receipts) == 0 {
		return nil, nil
	}
	taken, unavailable, err := l.takeAudited(request, receipts)
	if err != nil || len(taken) == 0 {
		return nil, err
	}
	index := &AuditExportIndex{RunID: l.host.config.RunID, Lane: request.Lane, FromSeat: request.SeatID, ToSeat: request.To,
		ReceiptsSequence: request.Receipts, MerkleRoot: tree.root(), BatchReceipts: len(request.Batch.Receipts), Receipts: receipts}
	for len(taken) > 0 {
		index.Frames, index.Unavailable = make([]AuditExportFrame, 0, len(taken)), append([]uint64{}, unavailable...)
		payloads := make([][]byte, 0, len(taken))
		for _, frame := range taken {
			index.Frames = append(index.Frames, frame.indexed())
			payloads = append(payloads, frame.payload)
		}
		slices.Sort(index.Unavailable)
		encoded, err := EncodeAuditIndex(index)
		if errors.Is(err, errAuditIndexTooLarge) {

			longest := 0
			for at, frame := range taken {
				if len(frame.items) > len(taken[longest].items) {
					longest = at
				}
			}
			unavailable = append(unavailable, taken[longest].position)
			taken = slices.Delete(taken, longest, longest+1)
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := writeAuditExport(w, encoded, payloads); err != nil {
			return nil, err
		}
		frames := make([]AuditFrame, len(taken))
		for at, frame := range taken {
			frames[at] = AuditFrame{Position: frame.position, StreamID: frame.ref.StreamID, Seq: frame.ref.Seq}
		}
		return frames, nil
	}
	return nil, nil
}

func (l *Lanes) takeAudited(request AuditExportRequest, receipts []AuditReceipt) ([]exportedFrame, []uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	seat := l.local[request.SeatID]
	if seat == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotLocalSeat, request.SeatID)
	}
	var retained *retention
	if lane := l.lanes[request.Lane]; lane != nil && lane.Audited {
		retained = seat.retained[lane.Name]
	}
	known := make([]bool, len(receipts))
	for at := range receipts {
		receipt := receipts[at].Receipt
		var log *auditStream
		if id, err := streamID(receipt.StreamID); err == nil && retained != nil {
			log = retained.streams[id]
		}
		receipts[at].Lost = log.lostWithin(receipt.Seq)
		lost := uint64(0)
		for _, span := range receipts[at].Lost {
			lost += span[1] - span[0] + 1
		}
		known[at] = receipt.Seq[1]-receipt.Seq[0]+1 == receipt.Frames+lost
	}
	var taken []exportedFrame
	var unavailable []uint64
	for _, position := range request.Positions {
		ref, found := AuditFrameAt(receipts, position)
		if !found || !known[ref.Receipt] || retained == nil {
			unavailable = append(unavailable, position)
			continue
		}
		frame, kept := retained.exportable(ref, receipts[ref.Receipt].Receipt, request.To)
		if !kept {
			unavailable = append(unavailable, position)
			continue
		}
		frame.position = position
		taken = append(taken, frame)
	}
	return taken, unavailable, nil
}

func (r *retention) exportable(ref AuditFrameRef, receipt Receipt, to string) (exportedFrame, bool) {
	id, err := streamID(ref.StreamID)
	if err != nil {
		return exportedFrame{}, false
	}
	log := r.streams[id]
	if log == nil || ref.Seq < log.first || receipt.Seq[1] < ref.Seq || receipt.Seq[1]-log.first >= uint64(len(log.items)) {
		return exportedFrame{}, false
	}
	for _, frame := range r.perPeer[to] {
		if frame.stream == id && frame.seq == ref.Seq {
			items := log.items[ref.Seq-log.first : receipt.Seq[1]-log.first+1]
			return exportedFrame{ref: ref, stream: id, payload: frame.payload, items: items}, true
		}
	}
	return exportedFrame{}, false
}

func (frame exportedFrame) indexed() AuditExportFrame {
	chain := make([]AuditChainItem, len(frame.items))
	for at, item := range frame.items {
		chain[at] = AuditChainItem{Header: hex.EncodeToString(item.header), PayloadSHA256: hex.EncodeToString(item.digest[:])}
	}
	return AuditExportFrame{Position: frame.position, Receipt: frame.ref.Receipt, StreamID: frame.ref.StreamID, Seq: frame.ref.Seq,
		PayloadBytes: uint64(len(frame.payload)), PrevHead: hex.EncodeToString(frame.items[0].prev[:]), Chain: chain}
}

func streamID(text string) ([16]byte, error) {
	var id [16]byte
	data, err := hex.DecodeString(text)
	if err != nil || len(data) != len(id) {
		return id, errors.New("runstream: a stream id is 16 bytes of hex")
	}
	copy(id[:], data)
	return id, nil
}
