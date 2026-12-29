package seat

import (
	"encoding/json"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"strings"
	"testing"
)

func TestSeatsKeepSandboxRuntimesAndRefuseLegacyNode(t *testing.T) {
	h, err := NewSeatHandler(SeatConfig{Config: computehost.Config{ScratchRoot: t.TempDir(), RegistryHosts: []string{"registry.example"}, AllowedPermissions: []string{"*"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, runtime := range []string{"oci", "wasi", "node-legacy", ""} {
		slot := runseat.SlotAction{Slot: "train", Package: "@beam/train", Version: "1.0.0", ArtifactSHA256: strings.Repeat("a", 64), Entrypoint: "action.wasm", RegistryArtifact: contracts.ActionRegistryArtifact{URL: "https://registry.example/action", MediaType: "application/wasm"}, Sandbox: contracts.ActionSandbox{Runtime: runtime, OCIImage: "registry.example/train@sha256:" + strings.Repeat("b", 64), Fuel: 1000}, ImagePull: true}
		seat := runseat.Seat{RunID: "run-1", SeatID: "seat-1", AttemptID: "attempt-1", Lifetime: "task", Slots: []runseat.SlotAction{slot}}
		payload, err := json.Marshal(seat)
		if err != nil {
			t.Fatal(err)
		}
		err = h.Validate(domain.Spec{Kind: domain.KindRunSeat, Payload: payload})
		if (runtime == "oci" || runtime == "wasi") && err != nil {
			t.Fatalf("%s refused: %v", runtime, err)
		}
		if (runtime == "node-legacy" || runtime == "") && err == nil {
			t.Fatalf("legacy %q accepted", runtime)
		}
	}
}
