package seat

import (
	"context"
	"log"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (s *seatSession) handoff(ctx context.Context, message runseat.Message) {
	seatID := s.host.seat.SeatID
	var requestID string
	switch {
	case message.Type == runseat.MessageCloneExport && message.CloneExport != nil:
		requestID = message.CloneExport.RequestID
	case message.Type == runseat.MessageCloneImport && message.CloneImport != nil:
		requestID = message.CloneImport.RequestID
	default:
		log.Printf("run seat %s: %s without its message", seatID, message.Type)
		return
	}
	if s.lanes == nil {
		log.Printf("run seat %s: %s %s for a seat without a seat socket; ignored", seatID, message.Type, requestID)
		return
	}
	key := message.Type + "/" + requestID
	s.mu.Lock()
	taken := s.handoffs[key]
	if s.handoffs == nil {
		s.handoffs = map[string]bool{}
	}
	s.handoffs[key] = true
	s.mu.Unlock()
	if taken {
		log.Printf("run seat %s: %s %s is taken already; ignored", seatID, message.Type, requestID)
		return
	}
	if message.Type == runseat.MessageCloneExport {
		go s.exportState(ctx, *message.CloneExport)
		return
	}
	go s.importState(ctx, *message.CloneImport, message.Peers)
}

func (s *seatSession) laneHandoff(requestID string) runseat.LaneHandoff {
	seat := s.host.seat
	return runseat.LaneHandoff{RunID: seat.RunID, SeatID: seat.SeatID, AttemptID: seat.AttemptID, RequestID: requestID}
}

func (s *seatSession) exportState(ctx context.Context, message runcontrol.CloneExport) {
	host := s.host
	handoff := s.laneHandoff(message.RequestID)
	handoff.ForSeat = message.ForSeat
	path, err := s.lanes.host.ExportState(ctx, handoff)
	if err != nil {
		log.Printf("run seat %s: clone export %s for %s: %v", host.seat.SeatID, message.RequestID, message.ForSeat, err)
		return
	}
	file, err := jailPath(host.workspace, path)
	if err != nil {
		log.Printf("run seat %s: clone export %s: state %q: %v", host.seat.SeatID, message.RequestID, path, err)
		return
	}
	digest, size, err := host.storeArtifact(file, false)
	if err != nil {
		log.Printf("run seat %s: clone export %s: hold the state %q: %v", host.seat.SeatID, message.RequestID, path, err)
		return
	}
	host.emit(ctx, runseat.Event{Kind: runseat.EventCloneExported, CloneExported: &runcontrol.CloneExported{SeatID: host.seat.SeatID,
		RequestID: message.RequestID, ForSeat: message.ForSeat,
		Artifact: runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: size, MediaType: cloneStateMediaType}}}, false)
}

const cloneStateMediaType = "application/octet-stream"

func (s *seatSession) importState(ctx context.Context, message runcontrol.CloneImport, peers []runseat.Peer) {
	host := s.host
	staged := runcontrol.StagedArtifact{Path: message.Path, Artifact: message.Artifact}
	if failure := host.stage(ctx, staged, peers, time.Now().Add(seatInputWait)); failure != nil {
		log.Printf("run seat %s: clone import %s from %s: %v", host.seat.SeatID, message.RequestID, message.FromSeat, failure)
		return
	}
	handoff := s.laneHandoff(message.RequestID)
	handoff.Path = message.Path
	if err := s.lanes.host.ImportState(ctx, handoff); err != nil {
		log.Printf("run seat %s: clone import %s from %s: %v", host.seat.SeatID, message.RequestID, message.FromSeat, err)
		return
	}
	digest, _ := computehost.NormalizedSHA256(message.Artifact.SHA256)
	host.emit(ctx, runseat.Event{Kind: runseat.EventCloneImported, CloneImported: &runcontrol.CloneImported{SeatID: host.seat.SeatID,
		RequestID: message.RequestID, FromSeat: message.FromSeat,
		Artifact: runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: message.Artifact.SizeBytes, MediaType: message.Artifact.MediaType}}}, false)
}
