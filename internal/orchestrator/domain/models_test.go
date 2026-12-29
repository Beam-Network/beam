package domain

import "testing"

func TestOrchestratorHotkeyIsOptional(t *testing.T) {
	if err := (Orchestrator{OrchestratorID: "orchestrator-standalone"}).Validate(); err != nil {
		t.Fatalf("standalone Orchestrator should not require a Bittensor hotkey: %v", err)
	}
}

func TestOrchestratorIDRemainsRequired(t *testing.T) {
	if err := (Orchestrator{Hotkey: "optional-hotkey"}).Validate(); err == nil {
		t.Fatal("expected missing orchestrator_id to be rejected")
	}
}
