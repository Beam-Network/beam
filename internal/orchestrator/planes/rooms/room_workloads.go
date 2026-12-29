package rooms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (p *Plane) handleRoomWorkload(ctx context.Context, payload []byte, cancel bool) error {
	if !cancel {
		return p.workloads.Submit(ctx, payload)
	}
	var request contracts.RoomWorkloadCancelWire
	if err := decodeStrictRoomWire(payload, &request); err != nil {
		return err
	}
	return p.workloads.Cancel(ctx, request)
}

func decodeStrictRoomWire(encoded []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("room workload wire message contains trailing JSON")
	}
	return nil
}

type workloadSink struct {
	control *session.Control
}

var _ roomworkloads.Sink = workloadSink{}

func (sink workloadSink) submitRoomWorkload(ctx context.Context, messageType string, encoded []byte) error {
	var payload any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return err
	}
	return sink.control.Request(ctx, messageType, payload)
}

func (sink workloadSink) SubmitRoomWorkloadProgress(ctx context.Context, value contracts.RoomGenericProgress) error {
	encoded, err := encodeRoomWorkloadProgress(value)
	if err != nil {
		return err
	}
	return sink.submitRoomWorkload(ctx, "room_workload_progress", encoded)
}

func (sink workloadSink) SubmitRoomWorkloadRuntime(ctx context.Context, value contracts.RoomWorkloadRuntimeWire) error {
	return sink.control.Request(ctx, contracts.RoomWorkloadRuntimeType, value)
}

func (sink workloadSink) SubmitRoomWorkloadResult(ctx context.Context, value contracts.RoomGenericResult) error {
	encoded, err := encodeRoomWorkloadResult(value, time.Now().UTC())
	if err != nil {
		return err
	}
	return sink.submitRoomWorkload(ctx, "room_workload_result", encoded)
}

func (sink workloadSink) SubmitRoomWorkloadStatus(context.Context, json.RawMessage) error {
	return nil
}

func (sink workloadSink) SubmitRoomWorkloadProvisioningResult(ctx context.Context,
	value contracts.RoomWorkloadProvisioningResultWire) error {
	return sink.control.Request(ctx, "room_workload_provisioning_result", value)
}

func encodeRoomWorkloadProgress(value contracts.RoomGenericProgress) ([]byte, error) {
	if !validRoomWireIdentity(value.Identity) || value.At.IsZero() || !json.Valid(value.Details) {
		return nil, errors.New("room workload progress timestamp or typed details are invalid")
	}
	return json.Marshal(contracts.RoomWorkloadProgressWire[json.RawMessage]{Type: contracts.RoomWorkloadProgressType,
		SchemaVersion: contracts.RoomWorkloadSchema, Kind: value.Identity.Kind, WorkloadID: value.Identity.WorkloadID,
		UnitID: value.Identity.UnitID, Epoch: value.Identity.Epoch, Attempt: value.Identity.Attempt,
		WorkerID: value.Identity.WorkerID, ProgressID: fmt.Sprintf("%s/%d", value.Identity.UnitID, value.At.UnixNano()),
		ReportedAt: value.At.UTC(), Details: value.Details})
}

func encodeRoomWorkloadResult(value contracts.RoomGenericResult, reportedAt time.Time) ([]byte, error) {
	if !validRoomWireIdentity(value.Identity) || reportedAt.IsZero() || !json.Valid(value.Details) {
		return nil, errors.New("room workload result timestamp or typed details are invalid")
	}
	failures := append(make([]contracts.RoomWorkloadFailure, 0, len(value.Failures)), value.Failures...)
	for index := range failures {
		if failures[index].Detail != nil && len(*failures[index].Detail) > 1024 {
			truncated := (*failures[index].Detail)[:1024]
			failures[index].Detail = &truncated
		}
	}
	return json.Marshal(contracts.RoomWorkloadResultWire[json.RawMessage]{Type: contracts.RoomWorkloadResultType,
		SchemaVersion: contracts.RoomWorkloadSchema, Kind: value.Identity.Kind, WorkloadID: value.Identity.WorkloadID,
		UnitID: value.Identity.UnitID, Epoch: value.Identity.Epoch, Attempt: value.Identity.Attempt,
		WorkerID: value.Identity.WorkerID, ResultID: fmt.Sprintf("%s/result/%d", value.Identity.UnitID, value.Identity.Attempt),
		ReportedAt: reportedAt.UTC(), Details: value.Details, Failures: failures})
}

func validRoomWireIdentity(identity contracts.RoomWorkloadIdentity) bool {
	return contracts.IsLogicalRoomWorkloadKind(identity.Kind) && identity.WorkloadID != "" && identity.UnitID != "" &&
		identity.Epoch > 0 && identity.Attempt > 0 && identity.WorkerID != ""
}
