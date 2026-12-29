package seat

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func shapeVectorPayload(t *testing.T, name string) json.RawMessage {
	t.Helper()
	data, err := os.ReadFile("../../../../workload/contracts/runcontrol/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	return vector.Payload
}

func TestTaskRequestCarriesTheShape(t *testing.T) {
	var invoke runcontrol.TaskInvoke
	if err := json.Unmarshal(shapeVectorPayload(t, "member-host-v1/valid/task_invoke-shape.json"), &invoke); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(taskContext(invoke, nil)["shape"])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"decision":1,"kind":"islands","seats":2,"gpus":{"count":4,"offset":4,"total":8},"outer":"merge"}`
	if string(encoded) != want {
		t.Fatalf("request.json shape = %s, want %s", encoded, want)
	}
	invoke.Context.Shape = nil
	if _, found := taskContext(invoke, nil)["shape"]; found {
		t.Fatal("a seat of a role that is not reshapeable got a shape")
	}
}

func TestStepOpenKeepsItsShapeContext(t *testing.T) {
	decoded, err := runcontrol.DecodeHostFrame(shapeVectorPayload(t, "member-run-v3/valid/step.open-context-shape.json"))
	if err != nil {
		t.Fatal(err)
	}
	open, ok := decoded.(*runcontrol.FrameStepOpenMessage)
	if !ok {
		t.Fatalf("decoded %T, want a step.open", decoded)
	}
	if open.Context == nil || open.Context.Shape.Decision != 2 || open.Context.Shape.GPUs.Offset != 3 || open.Context.Shape.GPUs.Total != 7 {
		t.Fatalf("step.open context = %+v", open.Context)
	}

	encoded, _ := json.Marshal(open)
	var again runcontrol.FrameStepOpenMessage
	if err := json.Unmarshal(encoded, &again); err != nil || again.Context == nil || again.Context.Shape != open.Context.Shape {
		t.Fatalf("re-encoded step.open lost its context: %s", encoded)
	}
}
