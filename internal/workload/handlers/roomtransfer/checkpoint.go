package roomtransfer

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type checkpointValue struct {
	SourceReads    map[int64]contracts.SourceReadEvidence  `json:"source_reads,omitempty"`
	BatchID        string                                  `json:"batch_id"`
	TransferID     string                                  `json:"transfer_id"`
	LaneID         string                                  `json:"lane_id"`
	SourceReceipts map[int64]contracts.SourceRangeReceipt  `json:"source_receipts"`
	TargetReceipts map[string]contracts.TargetRangeReceipt `json:"target_receipts"`
	FinalReceipts  map[string]contracts.FinalTargetReceipt `json:"final_receipts"`
	StorageResults map[string]contracts.StorageRangeResult `json:"storage_results,omitempty"`

	PeerObservations map[string][]contracts.RoomPeerObservation `json:"peer_observations,omitempty"`
}

func validateTransfer(transfer contracts.RoomTransfer, now time.Time) error {
	validProtection := transfer.SchemaVersion == contracts.RoomTransferSchemaVersion && transfer.Protection.Valid()
	if transfer.SchemaVersion == contracts.RoomStorageSchemaVersion {
		validProtection = transfer.Protection.Storage()
	}
	if !validProtection || transfer.BatchID == "" || transfer.RoomID == "" ||
		transfer.ChannelID == "" || transfer.PublicationID == "" || transfer.TransferID == "" || transfer.LaneID == "" ||
		transfer.SnapshotVersion == 0 || transfer.Attempt <= 0 {
		return errors.New("room transfer identity or schema is invalid")
	}
	if transfer.FileSizeBytes <= 0 || transfer.ChunkSizeBytes <= 0 ||
		transfer.ChunkCount != (transfer.FileSizeBytes+transfer.ChunkSizeBytes-1)/transfer.ChunkSizeBytes ||
		transfer.ChunkStart < 0 || transfer.ChunkEnd < transfer.ChunkStart || transfer.ChunkEnd >= transfer.ChunkCount {
		return errors.New("room transfer file or lane range is invalid")
	}
	if len(transfer.Targets) == 0 || len(transfer.Targets) > maxTargets {
		return errors.New("room transfer target count is invalid")
	}
	if err := transfer.SourceLease.Validate(contracts.TunnelLeaseRoleSourceRead, "", now); err != nil || pathToken(transfer.SourceLease) == "" {
		return fmt.Errorf("source lease: %w", err)
	}
	seen := make(map[string]bool, len(transfer.Targets))
	hasStorage := transfer.SourceLease.Storage != nil
	for _, target := range transfer.Targets {
		hasStorage = hasStorage || target.Lease.Storage != nil
		if target.MemberID == "" || seen[target.MemberID] {
			return errors.New("room transfer target identity is invalid")
		}
		seen[target.MemberID] = true
		if err := target.Lease.Validate(contracts.TunnelLeaseRoleTargetWrite, target.MemberID, now); err != nil || pathToken(target.Lease) == "" {
			return fmt.Errorf("target %s lease: %w", target.MemberID, err)
		}
	}
	if hasStorage != transfer.Protection.Storage() {
		return errors.New("room protection does not match its endpoint snapshot")
	}
	for _, lease := range append([]contracts.TunnelLease{transfer.SourceLease}, targetLeases(transfer.Targets)...) {
		expected := contracts.RoomTransferDirectCapability
		if transfer.Protection.Storage() {
			expected = contracts.RoomStorageCapability
		}
		if lease.Protocol != expected {
			return errors.New("hybrid assignment contains a non-hybrid lease")
		}
	}
	return nil
}

func validProtectedChunk(payload []byte, protection contracts.RoomTransferProtection, plaintextLength int64) bool {
	if protection.Storage() {
		return int64(len(payload)) == plaintextLength
	}
	return protection.Valid() && int64(len(payload)) == plaintextLength+protectedChunkOverhead && payload[0] == 1 &&
		binary.BigEndian.Uint64(payload[1:9]) == protection.KeyEpoch
}

func verifyCheckpoint(transfer contracts.RoomTransfer, resume checkpointValue, now time.Time) error {
	for index, read := range resume.SourceReads {
		if read.ChunkIndex != index || read.Validate(transfer.FileSizeBytes, transfer.ChunkSizeBytes, transfer.ChunkStart, transfer.ChunkEnd, transfer.Protection) != nil {
			return errors.New("source read checkpoint does not match assignment")
		}
	}
	targets := make(map[string]contracts.RoomTransferDestination, len(transfer.Targets))
	for _, target := range transfer.Targets {
		targets[target.MemberID] = target
	}
	for key, receipt := range resume.TargetReceipts {
		target, ok := targets[receipt.TargetMemberID]
		if !ok || key != receiptKey(receipt.TargetMemberID, receipt.ChunkIndex) || receipt.Verify(target.Lease.AgentPublicKey, now) != nil {
			return errors.New("room transfer checkpoint contains invalid target evidence")
		}
	}
	for key, evidence := range resume.StorageResults {
		lease := transfer.SourceLease
		if evidence.Role == contracts.TunnelLeaseRoleTargetWrite {
			target, ok := targets[evidence.MemberID]
			if !ok {
				return errors.New("storage checkpoint target is outside the assignment")
			}
			lease = target.Lease
		}
		offset, length := storageRange(transfer, evidence.ChunkIndex)
		if lease.Storage == nil || evidence.Role != lease.Role || evidence.MemberID != lease.Storage.MemberID ||
			key != storageResultKey(evidence) || evidence.LeaseID != lease.LeaseID || evidence.ChunkIndex < transfer.ChunkStart ||
			evidence.ChunkIndex > transfer.ChunkEnd || evidence.Offset != offset || evidence.Length != length ||
			evidence.CompletedAt.IsZero() || evidence.CompletedAt.After(now.Add(time.Minute)) || len(evidence.RangeSHA256) != 64 ||
			(evidence.Role == contracts.TunnelLeaseRoleTargetWrite && (evidence.UploadID == "" || evidence.ETag == "" || evidence.PartNumber != contracts.MultipartPartNumber(evidence.ChunkIndex))) {
			return errors.New("storage checkpoint evidence does not match the assignment")
		}
	}
	return nil
}

func result(transfer contracts.RoomTransfer, resume checkpointValue, failures []contracts.RoomFailure, bytesProcessed int64) (domain.Result, error) {
	sources := make([]contracts.SourceRangeReceipt, 0, len(resume.SourceReceipts))
	for _, receipt := range resume.SourceReceipts {
		sources = append(sources, receipt)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].ChunkIndex < sources[j].ChunkIndex })
	targets := make([]contracts.TargetRangeReceipt, 0, len(resume.TargetReceipts))
	for _, receipt := range resume.TargetReceipts {
		targets = append(targets, receipt)
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].TargetMemberID == targets[j].TargetMemberID {
			return targets[i].ChunkIndex < targets[j].ChunkIndex
		}
		return targets[i].TargetMemberID < targets[j].TargetMemberID
	})
	finals := make([]contracts.FinalTargetReceipt, 0, len(resume.FinalReceipts))
	missing := make([]contracts.RoomMissingCells, 0)
	for _, target := range transfer.Targets {
		if final, ok := resume.FinalReceipts[target.MemberID]; ok {
			finals = append(finals, final)
		}
		entry := contracts.RoomMissingCells{TargetMemberID: target.MemberID}
		for index := transfer.ChunkStart; index <= transfer.ChunkEnd; index++ {
			if !targetDelivered(resume, target, index) {
				entry.ChunkIndices = append(entry.ChunkIndices, index)
			}
		}
		if len(entry.ChunkIndices) > 0 {
			missing = append(missing, entry)
		}
	}
	outputs := map[string]string{}
	sourceReads := make([]contracts.SourceReadEvidence, 0, len(resume.SourceReads))
	for _, read := range resume.SourceReads {
		sourceReads = append(sourceReads, read)
	}
	sort.Slice(sourceReads, func(i, j int) bool { return sourceReads[i].ChunkIndex < sourceReads[j].ChunkIndex })
	storageResults := make([]contracts.StorageRangeResult, 0, len(resume.StorageResults))
	for _, evidence := range resume.StorageResults {
		storageResults = append(storageResults, evidence)
	}
	sort.Slice(storageResults, func(i, j int) bool { return storageResultKey(storageResults[i]) < storageResultKey(storageResults[j]) })
	for key, value := range map[string]any{"source_reads": sourceReads, "source_receipts": sources, "target_receipts": targets,
		"final_target_receipts": finals, "missing": missing, "room_failures": failures, "storage_results": storageResults} {
		encoded, err := json.Marshal(value)
		if err != nil {
			return domain.Result{}, err
		}
		outputs[key] = string(encoded)
	}
	var observations []contracts.RoomPeerObservation
	for _, target := range transfer.Targets {
		observations = append(observations, resume.PeerObservations[target.MemberID]...)
	}
	if selected := contracts.SelectRoomPeerObservations(observations); len(selected) > 0 {
		encoded, err := json.Marshal(selected)
		if err != nil {
			return domain.Result{}, err
		}
		outputs["peer_observations"] = string(encoded)
	}
	return domain.Result{BytesProcessed: bytesProcessed, Outputs: outputs}, nil
}

func initializeCheckpoint(value *checkpointValue) {
	if value.SourceReads == nil {
		value.SourceReads = map[int64]contracts.SourceReadEvidence{}
	}
	if value.StorageResults == nil {
		value.StorageResults = map[string]contracts.StorageRangeResult{}
	}
	if value.SourceReceipts == nil {
		value.SourceReceipts = map[int64]contracts.SourceRangeReceipt{}
	}
	if value.TargetReceipts == nil {
		value.TargetReceipts = map[string]contracts.TargetRangeReceipt{}
	}
	if value.FinalReceipts == nil {
		value.FinalReceipts = map[string]contracts.FinalTargetReceipt{}
	}
	if value.PeerObservations == nil {
		value.PeerObservations = map[string][]contracts.RoomPeerObservation{}
	}
}

func saveCheckpoint(ctx context.Context, schema string, value checkpointValue, lastRange string) error {
	err := workloadcheckpoint.Save(ctx, schema, map[string]string{
		"batch_id": value.BatchID, "transfer_id": value.TransferID, "lane_id": value.LaneID,
		"last_range": lastRange, "delivered_ranges": strconv.Itoa(len(value.TargetReceipts)),
	}, value)
	if errors.Is(err, workloadcheckpoint.ErrUnavailable) {
		return nil
	}
	return err
}

func reportRuntime(ctx context.Context, runtime contracts.DirectRoomTransferRuntime) {
	encoded, _ := json.Marshal(runtime)
	workloadprogress.Report(ctx, map[string]string{"phase": "ready", "room_transfer_runtime": string(encoded)})
}

func decodeTransfer(spec domain.Spec) (contracts.RoomTransfer, error) {
	var transfer contracts.RoomTransfer
	if err := json.Unmarshal(spec.Payload, &transfer); err != nil {
		return transfer, fmt.Errorf("decode room transfer: %w", err)
	}
	return transfer, nil
}

func decodeJSON(request *http.Request, destination any) error {
	return json.NewDecoder(io.LimitReader(request.Body, maxReceiptBytes+1)).Decode(destination)
}

func decodeHeader[T any](value string) (T, error) {
	var result T
	encoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(encoded) == 0 || len(encoded) > maxReceiptBytes {
		return result, errors.New("invalid receipt header")
	}
	err = json.Unmarshal(encoded, &result)
	return result, err
}
