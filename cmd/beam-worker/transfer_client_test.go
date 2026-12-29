//go:build !devfault

package main

import "testing"

func TestProductionBuildKeepsTheDefaultTransferClient(t *testing.T) {
	if client := transferHTTPClient(); client != nil {
		t.Fatalf("transferHTTPClient() = %v, want nil outside the devfault build", client)
	}
}
