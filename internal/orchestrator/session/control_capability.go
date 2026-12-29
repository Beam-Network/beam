package session

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (control *Control) publishCapability(ctx context.Context, force bool) error {
	now := time.Now().UTC()
	manifest := control.CapabilityManifest(now)
	fingerprint := capabilityManifestFingerprint(manifest)
	if !force && fingerprint == control.lastCapabilityFingerprint {
		return nil
	}
	reply, err := control.RequestReply(ctx, "capability_update", manifest)
	if err != nil {
		return err
	}
	if !capabilityApplied(reply) {

		log.Printf("BeamCore accepted capability_update without applying it (a newer manifest is held): sent again with the next heartbeat")
		return nil
	}
	control.lastCapabilityFingerprint = fingerprint
	return nil
}

func capabilityApplied(reply []byte) bool {
	var acknowledgement struct {
		Applied *bool `json:"applied"`
	}
	if err := json.Unmarshal(reply, &acknowledgement); err != nil || acknowledgement.Applied == nil {
		return true
	}
	return *acknowledgement.Applied
}

func (control *Control) CapabilityManifest(now time.Time) contracts.CapabilityManifest {
	version := control.config.SoftwareVersion
	if version == "" {
		version = "0.2.0"
	}
	attached := control.families.attached
	capabilities := make([]string, 0, 8)
	familyCapabilities := func(family ControlFamily) {
		if !attached(family) {
			return
		}
		for _, plane := range control.routes.planes[family] {
			capabilities = append(capabilities, plane.Capabilities(family)...)
		}
	}
	for _, family := range ControlFamilies() {
		if family != FamilyStorageProbeRelay {
			familyCapabilities(family)
		}
	}
	availableConnections := int64(0)
	if len(capabilities) > 0 {
		availableConnections = 1
	}

	familyCapabilities(FamilyStorageProbeRelay)
	manifest := contracts.NewOrchestratorCapabilityManifest(
		control.config.Hotkey,
		version,
		capabilities,
		availableConnections,
		availableConnections,
		now,
	)
	return manifest
}

func capabilityManifestFingerprint(manifest contracts.CapabilityManifest) string {
	payload := struct {
		SoftwareVersion string                    `json:"software_version"`
		Protocols       []contracts.ProtocolRange `json:"protocols"`
		Capabilities    []string                  `json:"capabilities"`
		Capacity        struct {
			MaxConnections       int64 `json:"max_connections"`
			AvailableConnections int64 `json:"available_connections"`
		} `json:"capacity"`
	}{
		SoftwareVersion: manifest.SoftwareVersion,
		Protocols:       manifest.Protocols,
		Capabilities:    manifest.Capabilities,
	}
	payload.Capacity.MaxConnections = manifest.Capacity.MaxConnections
	payload.Capacity.AvailableConnections = manifest.Capacity.AvailableConnections
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(encoded)
}
