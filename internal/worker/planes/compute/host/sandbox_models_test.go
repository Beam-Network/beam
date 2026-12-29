package host

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestModelArgsMountReadOnlyAndNameModels(t *testing.T) {
	view := t.TempDir()
	args, err := modelArgs(map[string]string{"baseModel": view})
	if err != nil {
		t.Fatal(err)
	}
	source, err := filepath.Abs(view)
	if err != nil {
		t.Fatal(err)
	}
	if want := "--mount=type=bind,src=" + source + ",dst=/models/baseModel,readonly"; !slices.Contains(args, want) {
		t.Fatalf("args %v lack %s", args, want)
	}
	var named map[string]string
	if env := args[len(args)-1]; !strings.HasPrefix(env, "--env=BEAM_MODELS=") || json.Unmarshal([]byte(strings.TrimPrefix(env, "--env=BEAM_MODELS=")), &named) != nil ||
		named["baseModel"] != "/models/baseModel" || len(named) != 1 {
		t.Fatalf("BEAM_MODELS %v", args)
	}
	if args, err := modelArgs(nil); err != nil || args != nil {
		t.Fatalf("no models: %v %v", args, err)
	}
	if _, err := modelArgs(map[string]string{"Bad-Name": view}); err == nil {
		t.Fatal("a model slot name outside the schema was mounted")
	}
}
