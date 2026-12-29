package seat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type unlinkedTransport struct{}

func (unlinkedTransport) Dial(_ context.Context, _, nodeID string, _ circuit.OpenRequest) (*circuit.Conn, error) {
	return nil, fmt.Errorf("node %s and this Worker are both dial_only: no direct circuit link joins them", nodeID)
}

func (unlinkedTransport) AcceptFor(ctx context.Context, _, _ string) (*circuit.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

var wholePeer = runseat.Peer{SeatID: "s0-whole", AttemptID: "att_s0_whole", WorkerID: "worker_8", NodeID: "node_" + strings.Repeat("w", 27)}

func stagingSession(t *testing.T) *seatSession {
	t.Helper()
	session := partsSession(t, newWorkerExchange())
	session.host.seat.SeatID, session.host.seat.Hotkey, session.host.seat.ExchangeCircuitID = "s1-chain", "hotkey", "xch_staging"
	session.host.transport = unlinkedTransport{}
	return session
}

func heldArtifact(t *testing.T, session *seatSession, content string) runcontrol.StagedArtifact {
	t.Helper()
	staged := peerArtifact(content, session.host.seat.AttemptID)
	if err := os.WriteFile(filepath.Join(session.host.artifacts, staged.Artifact.SHA256), []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}
	return staged
}

func peerArtifact(content, attemptID string) runcontrol.StagedArtifact {
	digest := digestText(content)
	return runcontrol.StagedArtifact{Path: "inputs/" + digest, Artifact: runcontrol.ArtifactRef{SHA256: digest, SizeBytes: int64(len(content)),
		MediaType: "application/octet-stream", Location: runcontrol.Location{Kind: runcontrol.LocationSeatWorkspace, Hotkey: "hotkey",
			AttemptID: attemptID, Path: runseat.ArtifactPath(digest)}}}
}

func mergeRequestOf(nodeID string, seats []string, contributions ...runcontrol.StagedArtifact) map[string]any {
	list := []any{}
	for index, staged := range contributions {
		list = append(list, map[string]any{"contribution_sequence": 40 + index, "seat_id": seats[index], "path": staged.Path,
			"sha256": staged.Artifact.SHA256, "base_version": 2, "units": 8, "weight": 1})
	}
	frame := map[string]any{"type": runcontrol.FrameMergeRequest, "phase": partsStep.Phase, "round": partsStep.Round, "step_id": partsStep.StepID,
		"object": "weights", "base_version": 2, "closed_sequence": 39, "version": 3, "contributions": list, "output_path": "outputs/sparseloco-3/weights"}
	if nodeID != "" {
		frame["node_id"], frame["version"] = nodeID, nil
	}
	return frame
}

func (s *seatSession) stageAndForward(t *testing.T, frame map[string]any, artifacts ...runcontrol.StagedArtifact) []byte {
	t.Helper()
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	s.forward(context.Background(), runcontrol.SessionSignal{Frame: encoded, Artifacts: artifacts}, []runseat.Peer{wholePeer})
	select {
	case line := <-s.frames:
		return line
	default:
		return nil
	}
}

func (s *seatSession) eventsOf(kind string) []runseat.Event {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	var events []runseat.Event
	for _, event := range s.host.state.Events {
		if event.Kind == kind {
			events = append(events, event)
		}
	}
	return events
}

func (s *seatSession) leftFailed(t *testing.T, detail string) {
	t.Helper()
	left := s.eventsOf(runseat.EventLeft)
	if len(left) != 1 || left[0].Left.Reason != "failed" || left[0].Left.Failure == nil || left[0].Left.Failure.Code != "input_unavailable" ||
		left[0].Left.Failure.Detail == nil || !strings.Contains(*left[0].Left.Failure.Detail, detail) {
		t.Fatalf("left events %+v, want one failed input_unavailable naming %q", left, detail)
	}
}

func TestSessionStagingFailures(t *testing.T) {
	unlinked := "both dial_only: no direct circuit link joins them"
	t.Run("merge keeps what it can stage", func(t *testing.T) {
		session := stagingSession(t)
		own := heldArtifact(t, session, "the chain seat's own update\n")
		whole := peerArtifact("the whole seat's part 1\n", wholePeer.AttemptID)
		line := session.stageAndForward(t, mergeRequestOf("", []string{"s1-chain", "s0-whole"}, own, whole), own, whole)
		if line == nil {
			t.Fatal("the merge.request was not forwarded")
		}
		decoded, err := runcontrol.DecodeHostFrame(line)
		if err != nil {
			t.Fatalf("the forwarded merge.request is refused: %v", err)
		}
		merge := decoded.(*runcontrol.FrameMergeRequestMessage)
		if len(merge.Contributions) != 1 || merge.Contributions[0].SeatID != "s1-chain" || merge.Version == nil || *merge.Version != 3 {
			t.Fatalf("the program got %s, want the request with the seat's own contribution only", line)
		}
		dropped := session.eventsOf(runseat.EventContributionDropped)
		if len(dropped) != 1 {
			t.Fatalf("%d contribution_dropped events, want 1", len(dropped))
		}
		entry := dropped[0].ContributionDropped
		if entry == nil || entry.StepRef != partsStep || entry.SeatID != "s1-chain" || entry.NodeID != "" || entry.ContributionSequence != 41 ||
			entry.Item != nil || entry.Contributor != "s0-whole" || entry.Cause != runcontrol.DropInputUnavailable || !strings.Contains(entry.Detail, unlinked) {
			t.Fatalf("contribution_dropped %+v, want contribution 41 of s0-whole, input_unavailable, naming the missing link", entry)
		}
		if left := session.eventsOf(runseat.EventLeft); len(left) != 0 {
			t.Fatalf("the seat left: %+v", left)
		}
		session.mu.Lock()
		_, pending := session.merges[mergeKey{occurrence: partsStep}]
		session.mu.Unlock()
		if !pending {
			t.Fatal("the merge waits for no result")
		}
	})
	t.Run("final merge with nothing left", func(t *testing.T) {
		session := stagingSession(t)
		whole := peerArtifact("the whole seat's part 1\n", wholePeer.AttemptID)
		if line := session.stageAndForward(t, mergeRequestOf("", []string{"s0-whole"}, whole), whole); line != nil {
			t.Fatalf("the program got %s, want nothing to merge", line)
		}
		if dropped := session.eventsOf(runseat.EventContributionDropped); len(dropped) != 1 || dropped[0].ContributionDropped.Contributor != "s0-whole" {
			t.Fatalf("contribution_dropped events %+v, want s0-whole's", dropped)
		}
		if left := session.eventsOf(runseat.EventLeft); len(left) != 0 {
			t.Fatalf("the seat left: %+v", left)
		}
	})
	t.Run("intermediate node with nothing left", func(t *testing.T) {
		session := stagingSession(t)
		whole := peerArtifact("the whole seat's part 1\n", wholePeer.AttemptID)
		if line := session.stageAndForward(t, mergeRequestOf("r3-sparseloco-m0x1", []string{"s0-whole"}, whole), whole); line != nil {
			t.Fatalf("the program got %s", line)
		}
		if dropped := session.eventsOf(runseat.EventContributionDropped); len(dropped) != 0 {
			t.Fatalf("contribution_dropped events %+v for a node that fails", dropped)
		}
		session.leftFailed(t, "merge node r3-sparseloco-m0x1 has no contribution left to merge")
		session.leftFailed(t, unlinked)
	})
	t.Run("step input that will not arrive", func(t *testing.T) {
		session := stagingSession(t)
		parts := peerArtifact("the merged part 1\n", wholePeer.AttemptID)
		open := map[string]any{"type": runcontrol.FrameStepOpen, "phase": partsStep.Phase, "round": partsStep.Round + 1, "step_id": "train-chain",
			"slot": "stage", "duty": "compute", "inputs": []any{map[string]any{"port": "weights", "paths": []any{parts.Path}}}, "deadline_at": nil,
			"config_version": 0}
		if line := session.stageAndForward(t, open, parts); line != nil {
			t.Fatalf("the program got %s", line)
		}
		session.leftFailed(t, "pull "+parts.Artifact.SHA256+" from seat s0-whole: node "+wholePeer.NodeID+" and this Worker are "+unlinked)
	})
	t.Run("step input TR has not delivered by the deadline", func(t *testing.T) {
		session := stagingSession(t)
		late := peerArtifact("a part another orchestrator's seat sends\n", "att_elsewhere")
		late.Artifact.Location = runcontrol.Location{Kind: runcontrol.LocationSeatWorkspace, Hotkey: "other_hotkey", AttemptID: "att_elsewhere",
			Path: runseat.ArtifactPath(late.Artifact.SHA256)}
		past := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
		open := map[string]any{"type": runcontrol.FrameStepOpen, "phase": partsStep.Phase, "round": partsStep.Round + 1, "step_id": "train-chain",
			"slot": "stage", "duty": "compute", "inputs": []any{map[string]any{"port": "weights", "paths": []any{late.Path}}}, "deadline_at": past,
			"config_version": 0}
		if line := session.stageAndForward(t, open, late); line != nil {
			t.Fatalf("the program got %s", line)
		}

		if left := session.eventsOf(runseat.EventLeft); len(left) != 0 {
			t.Fatalf("the seat left: %+v", left)
		}
	})
}
