package node

import (
	"slices"
	"strings"
)

var planeEnvironmentExtras = map[string][]string{
	"compute": {"BEAM_SERVE_", "BEAM_PREDICT_", "BEAM_SANDBOX_", "HF_ENDPOINT"},
}

var nodeEnvironmentPrefixes = []string{"BEAM_WORKER_", "BEAM_WCP_", "BEAM_ORCHESTRATOR_", "BEAM_NODE_",
	"BEAM_CIRCUIT_", "BEAM_ACTION_", "BEAM_STORAGE_PROBE_", "BEAM_ENV"}

func allowedEnvironmentPrefix(plane, prefix string) bool {
	own := prefix == "BEAM_"+strings.ToUpper(plane)+"_" || slices.Contains(planeEnvironmentExtras[plane], prefix)
	return own && safeEnvironmentPrefix(prefix)
}

func safeEnvironmentPrefix(prefix string) bool {
	if prefix == "" {
		return false
	}
	for _, reserved := range nodeEnvironmentPrefixes {
		if strings.HasPrefix(reserved, prefix) || strings.HasPrefix(prefix, reserved) {
			return false
		}
	}
	return true
}
