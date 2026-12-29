package contracts

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomNetVectors(t *testing.T) {
	root := filepath.Join("testdata", "room-net")
	sums, err := os.Open(filepath.Join(root, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	defer sums.Close()
	listed := map[string]bool{}
	scanner := bufio.NewScanner(sums)
	for scanner.Scan() {
		want, name, ok := strings.Cut(scanner.Text(), "  ")
		if !ok {
			t.Fatalf("malformed SHA256SUMS line %q", scanner.Text())
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != want {
			t.Fatalf("%s differs from its SHA256SUMS entry: re-vendor the room-net vectors", name)
		}
		listed[name] = true
	}
	checked := 0
	for _, kind := range []string{"valid", "invalid"} {
		files, err := filepath.Glob(filepath.Join(root, kind, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no %s room-net vectors", kind)
		}
		for _, file := range files {
			name := kind + "/" + filepath.Base(file)
			if !listed[name] {
				t.Fatalf("%s is not in SHA256SUMS", name)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector struct {
				Schema      string          `json:"schema"`
				Message     string          `json:"message"`
				Description string          `json:"description"`
				Payload     json.RawMessage `json:"payload"`
				Expect      struct {
					Valid bool   `json:"valid"`
					Path  string `json:"path"`
				} `json:"expect"`
			}
			if err := json.Unmarshal(data, &vector); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if vector.Schema != "room.net" || vector.Expect.Valid != (kind == "valid") {
				t.Fatalf("%s: schema %q, expect.valid %v", name, vector.Schema, vector.Expect.Valid)
			}
			err = validateRoomNetVector(vector.Message, vector.Payload)
			switch {
			case vector.Expect.Valid && err != nil:
				t.Errorf("%s (%s): refused: %v", name, vector.Description, err)
			case !vector.Expect.Valid && err == nil:
				t.Errorf("%s (%s): accepted, want refused at %s", name, vector.Description, vector.Expect.Path)
			case !vector.Expect.Valid:
				t.Logf("%s: refused: %v", name, err)
			}
			checked++
		}
	}
	if checked != len(listed) {
		t.Fatalf("checked %d vectors, SHA256SUMS lists %d", checked, len(listed))
	}
	t.Logf("room-net vectors: %d checked", checked)
}

var (
	roomNetVectorNow    = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	roomNetVectorExpiry = time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
)

const (
	roomNetVectorSource = "btr_member_alice7f3a"
	roomNetVectorTarget = "btr_member_bob9c2b"
)

func validateRoomNetVector(message string, payload []byte) error {
	now := roomNetVectorNow
	switch message {
	case RoomWorkloadSubmit:
		var value RoomWorkloadSubmitWire[NetDefinitionDetails]
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		if err := value.Validate(now, false); err != nil {
			return err
		}
		return ValidateRoomNetDefinition(value.SourceMemberID, wireMembers(value.Targets), value.RequiredCapacity,
			value.Details, value.ExpiresAt, now)
	case RoomWorkloadOffer:
		var value RoomWorkloadOfferWire[NetUnitDetails]
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		if err := value.Validate(now, false); err != nil {
			return err
		}
		return ValidateRoomNetDefinition(value.SourceMemberID, wireMembers(value.DestinationSnapshot.Targets),
			value.RequiredCapacity, value.Details, value.OfferExpiresAt, now)
	case RoomWorkloadProvisioningResult:
		var value RoomWorkloadProvisioningResultWire
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if value.Type != RoomWorkloadProvisioningResult || value.SchemaVersion != RoomWorkloadSchema || value.WorkloadID == "" ||
			value.UnitID == "" || value.Epoch == 0 || value.Attempt == 0 || value.ProvisioningID == "" ||
			(value.Admitted && value.WorkerID == nil) || value.ReportedAt.IsZero() {
			return errors.New("incomplete provisioning result")
		}
		return roomNetKind(value.Kind)
	case RoomWorkloadRuntimeType:
		var value RoomWorkloadRuntimeWire
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if value.Type != RoomWorkloadRuntimeType || value.SchemaVersion != RoomWorkloadSchema || value.ReportedAt.IsZero() {
			return errors.New("incomplete runtime announcement")
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		var runtime RoomNetRuntime
		if err := decodeRoomNetStrict(value.Runtime, &runtime); err != nil {
			return err
		}
		identity := RoomWorkloadIdentity{WorkloadID: value.WorkloadID, Kind: value.Kind, SourceMemberID: roomNetVectorSource,
			UnitID: value.UnitID, Epoch: value.Epoch, Attempt: value.Attempt, WorkerID: value.WorkerID, ExpiresAt: roomNetVectorExpiry}
		return runtime.Validate(identity, []string{roomNetVectorTarget}, now)
	case RoomWorkloadProgressType:
		var value RoomWorkloadProgressWire[json.RawMessage]
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if value.Type != RoomWorkloadProgressType || value.SchemaVersion != RoomWorkloadSchema || value.WorkloadID == "" ||
			value.UnitID == "" || value.Epoch == 0 || value.Attempt == 0 || value.WorkerID == "" || value.ProgressID == "" {
			return errors.New("incomplete progress")
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		var details NetProgressDetails
		if err := decodeRoomNetStrict(value.Details, &details); err != nil {
			return err
		}
		if details.Runtime != nil {
			return errors.New("a runtime reaches BeamCore as room_workload_runtime, not as progress")
		}
		return ValidateRoomNetProgress(details, roomNetVectorTarget)
	case RoomWorkloadResultType:
		var value RoomWorkloadResultWire[json.RawMessage]
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if value.Type != RoomWorkloadResultType || value.SchemaVersion != RoomWorkloadSchema || value.ResultID == "" ||
			value.Failures == nil {
			return errors.New("incomplete result")
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		var details NetResultDetails
		if err := decodeRoomNetStrict(value.Details, &details); err != nil {
			return err
		}
		return ValidateRoomNetResult(details, roomNetVectorTarget)
	case RoomWorkloadStatusType:
		var value RoomWorkloadStatusWire[json.RawMessage]
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if value.Type != RoomWorkloadStatusType || value.SchemaVersion != RoomWorkloadSchema || value.Epoch == 0 ||
			len(value.Destinations) != 1 || value.Destinations[0].TargetMemberID != roomNetVectorTarget {
			return errors.New("incomplete status")
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		var details NetStatusDetails
		if err := decodeRoomNetStrict(value.Details, &details); err != nil {
			return err
		}
		return details.Validate()
	case RoomWorkloadCancel:
		var value RoomWorkloadCancelWire
		if err := decodeRoomNetStrict(payload, &value); err != nil {
			return err
		}
		if err := roomNetKind(value.Kind); err != nil {
			return err
		}
		return value.Validate()
	default:
		return fmt.Errorf("unknown room.net vector message %q", message)
	}
}

func roomNetKind(kind domain.Kind) error {
	if kind != domain.KindRoomNet {
		return fmt.Errorf("kind %s is not room.net", kind)
	}
	return nil
}

func wireMembers(targets []RoomWireTarget) []string {
	members := make([]string, 0, len(targets))
	for _, target := range targets {
		members = append(members, target.MemberID)
	}
	return members
}

func decodeRoomNetStrict(data []byte, value any) error {
	return decodeStrictMedia(data, value)
}
