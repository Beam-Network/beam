package runs

import (
	"context"
	"fmt"
	"log"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (r *RunConnector) handleAuditExport(ctx context.Context, message *runcontrol.AuditExport) {
	r.forward(ctx, message.RunID, message.SeatID, runseat.Message{Type: runseat.MessageAuditExport, AuditExport: message})
}

func (r *RunConnector) streamExportedEntry(seat runSeat, event runseat.Event) {
	if event.StreamExported == nil {
		log.Printf("seat %s: a stream export report without its payload; dropped", seat.seatID)
		return
	}
	payload := *event.StreamExported
	payload.SeatID = seat.seatID
	if payload.Frames == nil {
		payload.Frames = []runcontrol.AuditFrame{}
	}
	r.appendEntry(seat, runcontrol.EntryStreamExported, fmt.Sprintf("exported:%d:%s:%s", payload.Receipts, payload.Lane, payload.To), payload)
}

func auditedSenders(rows []runcontrol.StreamReceiptRow, holders map[string]runSeat) []string {
	var senders []string
	seen := map[string]bool{}
	for _, row := range rows {
		holder, found := holders[row.SeatID]
		if !found || seen[row.SeatID] || row.Dir != runcontrol.StreamDirOut || holder.offerStreams == nil {
			continue
		}
		if lane, declared := holder.offerStreams.Lanes[row.Lane]; declared && lane.Audit != nil {
			seen[row.SeatID] = true
			senders = append(senders, row.SeatID)
		}
	}
	return senders
}
