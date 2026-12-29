package runcontrol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type pairVector struct {
	Contract    string                    `json:"contract"`
	Description string                    `json:"description"`
	Directory   *LaneDirectory            `json:"directory"`
	Streams     map[string]LaneRule       `json:"streams"`
	Collectives map[string]CollectiveRule `json:"collectives"`
	Plan        json.RawMessage           `json:"plan"`
	Expect      struct {
		Directory *LaneDirectory         `json:"directory"`
		Pairs     map[string][][2]string `json:"pairs"`
		MaxDegree int                    `json:"max_degree"`
	} `json:"expect"`
}

func TestPairVectors(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "distributed-run-v1", "pairs", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no pair vectors: %v", err)
	}
	features := map[string]bool{}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector pairVector
			if err := json.Unmarshal(raw, &vector); err != nil {
				t.Fatal(err)
			}
			if vector.Contract != DistributedRunSchemaVersion {
				t.Fatalf("contract is %q", vector.Contract)
			}
			directory, lanes, collectives := LaneDirectory{}, vector.Streams, vector.Collectives
			if vector.Plan != nil {
				var plan struct {
					StreamPlan
					Collectives map[string]CollectiveRule `json:"collectives"`
				}
				if err := json.Unmarshal(vector.Plan, &plan); err != nil {
					t.Fatal(err)
				}
				directory, lanes, collectives = FullestLaneDirectory(plan.StreamPlan), plan.Streams, plan.Collectives
				if !sameJSON(t, directory, vector.Expect.Directory) {
					got, _ := json.Marshal(directory)
					t.Fatalf("the fullest cohort is %s", got)
				}
			} else {
				directory = *vector.Directory
			}
			if len(vector.Expect.Pairs) != len(lanes)+len(collectives) {
				t.Fatalf("expect.pairs lists %d lanes and collectives of %d", len(vector.Expect.Pairs), len(lanes)+len(collectives))
			}
			for name, collective := range collectives {
				pairs := [][2]string{}
				for _, pair := range CollectivePairs(directory, collectives, name) {
					pairs = append(pairs, [2]string{pair.From, pair.To})
				}
				want := vector.Expect.Pairs[name]
				if want == nil {
					want = [][2]string{}
				}
				if !reflect.DeepEqual(pairs, want) {
					t.Fatalf("collective %s's pairs are %v, want %v", name, pairs, want)
				}
				features["collective"] = true
				if collective.By == "shard" {
					features["collective_by_shard"] = true
				}
			}
			for name, lane := range lanes {
				pairs := [][2]string{}
				for _, pair := range LanePairs(directory, lanes, name) {
					pairs = append(pairs, [2]string{pair.From, pair.To})
				}
				want := vector.Expect.Pairs[name]
				if want == nil {
					want = [][2]string{}
				}
				if !reflect.DeepEqual(pairs, want) {
					t.Fatalf("lane %s's pairs are %v, want %v", name, pairs, want)
				}
				switch {
				case lane.Pair.All:
					features["all"] = true
				case lane.Pair.Hash != nil:
					features["hash"] = true
				case lane.Pair.Reverse != "":
					features["reverse"] = true
				case lane.Pair.Shard != "":
					features["shard"] = true
				}
				if lane.Pair.Within != "" {
					features["within"] = true
				}
				if lane.Pair.FromShard != "" {
					features["from_shard"] = true
				}
			}
			degree := 0
			for _, value := range LaneDegrees(directory, lanes) {
				degree = max(degree, value)
			}
			if degree != vector.Expect.MaxDegree {
				t.Fatalf("max_degree is %d, want %d", degree, vector.Expect.MaxDegree)
			}
		})
	}
	for _, feature := range []string{"all", "hash", "reverse", "shard", "within", "from_shard", "collective", "collective_by_shard"} {
		if !features[feature] {
			t.Errorf("no pair vector for %s", feature)
		}
	}
}

func sameJSON(t *testing.T, a, b any) bool {
	t.Helper()
	left, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	right, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var x, y any
	_ = json.Unmarshal(left, &x)
	_ = json.Unmarshal(right, &y)
	return reflect.DeepEqual(x, y)
}
