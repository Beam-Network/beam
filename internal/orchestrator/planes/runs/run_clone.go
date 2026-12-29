package runs

import (
	"context"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (r *RunConnector) handleCloneExport(ctx context.Context, message *runcontrol.CloneExport) {
	r.forward(ctx, message.RunID, message.SeatID, runseat.Message{Type: runseat.MessageCloneExport, CloneExport: message})
}

func (r *RunConnector) handleCloneImport(ctx context.Context, message *runcontrol.CloneImport) {
	r.forward(ctx, message.RunID, message.SeatID, runseat.Message{Type: runseat.MessageCloneImport, CloneImport: message,
		Peers: r.peersFor(message.RunID, []runcontrol.ArtifactRef{message.Artifact}, nil)})
}

func (r *RunConnector) cloneEntry(seat runSeat, event runseat.Event) {
	switch {
	case event.Kind == runseat.EventCloneExported && event.CloneExported != nil:
		payload := *event.CloneExported
		payload.SeatID = seat.seatID
		r.appendEntry(seat, runcontrol.EntryCloneExported, "clone:"+payload.RequestID, payload)
	case event.Kind == runseat.EventCloneImported && event.CloneImported != nil:
		payload := *event.CloneImported
		payload.SeatID = seat.seatID
		r.appendEntry(seat, runcontrol.EntryCloneImported, "clone:"+payload.RequestID, payload)
	}
}
