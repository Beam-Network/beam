package runcontrol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestBeamHubModelVectors(t *testing.T) {
	root := filepath.Join("testdata", "beam-hub-model-v1", "vectors")
	for _, folder := range []string{"valid", "invalid"} {
		entries, err := os.ReadDir(filepath.Join(root, folder))
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".json") {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			t.Fatalf("no %s vectors", folder)
		}
		for _, name := range names {
			raw, err := os.ReadFile(filepath.Join(root, folder, name))
			if err != nil {
				t.Fatal(err)
			}
			var vector struct {
				Kind   string          `json:"kind"`
				Reason string          `json:"reason"`
				Value  json.RawMessage `json:"value"`
			}
			if err := json.Unmarshal(raw, &vector); err != nil || vector.Kind != "served-model" {
				t.Fatalf("%s/%s: kind %q, %v", folder, name, vector.Kind, err)
			}
			if folder == "invalid" && vector.Reason == "" {
				t.Errorf("invalid/%s names no reason", name)
			}
			value, err := parseJSONTree(vector.Value)
			if err != nil {
				t.Fatalf("%s/%s: %v", folder, name, err)
			}
			c := &checker{}
			servedModel(c, "model", value)
			if folder == "valid" && len(c.issues) > 0 {
				t.Errorf("valid/%s is refused: %+v", name, c.issues)
			}
			if folder == "invalid" && len(c.issues) == 0 {
				t.Errorf("invalid/%s is accepted, but %s", name, vector.Reason)
			}
			endpoint, _ := value.(map[string]any)["endpoint"].(string)
			if (folder == "valid" || strings.HasPrefix(name, "endpoint-")) && (beamHubEndpointRule(endpoint) == "") != (folder == "valid") {
				t.Errorf("%s/%s: beamHubEndpointRule(%q) = %q (%s)", folder, name, endpoint, beamHubEndpointRule(endpoint), vector.Reason)
			}
		}
	}
}
