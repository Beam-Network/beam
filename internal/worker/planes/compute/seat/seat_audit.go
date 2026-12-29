package seat

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/Beam-Network/beam/internal/runstream"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (s *seatSession) auditExport(ctx context.Context, message runseat.Message) {
	seatID := s.host.seat.SeatID
	if message.AuditExport == nil {
		log.Printf("run seat %s: %s without its message", seatID, message.Type)
		return
	}
	audit := *message.AuditExport
	if s.lanes == nil {
		log.Printf("run seat %s: audit_export of record %d for a seat without a seat socket; ignored", seatID, audit.Receipts)
		return
	}
	key := fmt.Sprintf("%s/%d/%s/%s", message.Type, audit.Receipts, audit.Lane, audit.To)
	s.mu.Lock()
	taken := s.handoffs[key]
	if s.handoffs == nil {
		s.handoffs = map[string]bool{}
	}
	s.handoffs[key] = true
	s.mu.Unlock()
	if taken {
		log.Printf("run seat %s: %s is taken already; ignored", seatID, key)
		return
	}
	go s.exportAudit(ctx, audit)
}

func (s *seatSession) exportAudit(ctx context.Context, audit runcontrol.AuditExport) {
	host := s.host
	exported := runcontrol.StreamExported{SeatID: host.seat.SeatID, Lane: audit.Lane, To: audit.To, Receipts: audit.Receipts, Frames: []runcontrol.AuditFrame{}}
	batch, err := host.heldBatch(audit.Batch)
	if err != nil {

		log.Printf("run seat %s: audit_export of record %d (%s toward %s): %v; nothing exported", host.seat.SeatID, audit.Receipts, audit.Lane, audit.To, err)
	} else {
		reply, err := s.lanes.host.ExportAudit(ctx, runseat.LaneAudit{RunID: host.seat.RunID, SeatID: host.seat.SeatID, AttemptID: host.seat.AttemptID,
			MessageID: audit.MessageID, Lane: audit.Lane, To: audit.To, Receipts: audit.Receipts, Positions: audit.Positions,
			Batch: base64.StdEncoding.EncodeToString(batch)})
		if err != nil {
			log.Printf("run seat %s: audit_export of record %d: %v", host.seat.SeatID, audit.Receipts, err)
			return
		}
		if reply.Path != "" {
			file, err := jailPath(host.workspace, reply.Path)
			if err != nil {
				log.Printf("run seat %s: audit_export of record %d: the export at %q: %v", host.seat.SeatID, audit.Receipts, reply.Path, err)
				return
			}
			digest, size, err := host.storeArtifact(file, true)
			if err != nil {
				log.Printf("run seat %s: audit_export of record %d: hold the export: %v", host.seat.SeatID, audit.Receipts, err)
				return
			}
			exported.Frames = reply.Frames
			exported.Artifact = &runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: size, MediaType: runstream.AuditExportMediaType}
		}
	}
	host.emit(ctx, runseat.Event{Kind: runseat.EventStreamExported, StreamExported: &exported}, false)
}

func (s *seatHost) heldBatch(digest runcontrol.ArtifactDigest) ([]byte, error) {
	sha, err := computehost.NormalizedSHA256(digest.SHA256)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.artifacts, sha))
	if err != nil {
		return nil, fmt.Errorf("the batch %s is not held: %w", sha[:12], err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha || int64(len(data)) != digest.SizeBytes {
		return nil, fmt.Errorf("the held batch %s does not match its digest", sha[:12])
	}
	if len(data) > runseat.MaxHeldBatchBytes {
		return nil, errors.New("the held batch is above its bound")
	}
	return data, nil
}
