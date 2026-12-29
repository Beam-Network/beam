package checkpoint

import (
	"context"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestCheckpointSequenceAndRestore(t *testing.T) {
	initial := &domain.Checkpoint{WorkloadID: "work", AttemptID: "attempt", Kind: domain.KindTransferMultipart}
	var saved []domain.Checkpoint
	ctx := WithManager(context.Background(), initial, func(value domain.Checkpoint) error {
		saved = append(saved, value)
		return nil
	})
	if err := Save(ctx, "beam.test/1", map[string]string{"part": "1"}, map[string]int{"completed": 1}); err != nil {
		t.Fatal(err)
	}
	if err := Save(ctx, "beam.test/1", map[string]string{"part": "2"}, map[string]int{"completed": 2}); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved[0].Sequence != 1 || saved[1].Sequence != 2 {
		t.Fatalf("unexpected checkpoints: %+v", saved)
	}
	var payload map[string]int
	checkpoint, ok, err := Current(ctx, "beam.test/1", &payload)
	if err != nil || !ok || checkpoint.Cursor["part"] != "2" || payload["completed"] != 2 {
		t.Fatalf("checkpoint=%+v payload=%+v ok=%v err=%v", checkpoint, payload, ok, err)
	}
}
