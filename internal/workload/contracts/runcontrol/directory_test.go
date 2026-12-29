package runcontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type seatDirectoryVector struct {
	Contract      string          `json:"contract"`
	Description   string          `json:"description"`
	Message       json.RawMessage `json:"message"`
	Directory     json.RawMessage `json:"directory"`
	DirectoryText *string         `json:"directory_text"`
	Expect        struct {
		Valid bool            `json:"valid"`
		Error string          `json:"error"`
		Path  json.RawMessage `json:"path"`
	} `json:"expect"`
}

func TestSeatDirectoryVectors(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "distributed-run-v1", "directory", "seat", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no seat directory vectors: %v", err)
	}
	kinds := map[bool]bool{}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector seatDirectoryVector
			if err := json.Unmarshal(raw, &vector); err != nil {
				t.Fatal(err)
			}
			if vector.Contract != MemberHostSchemaVersion || (vector.Directory == nil) == (vector.DirectoryText == nil) {
				t.Fatalf("a seat directory vector is of %s, with directory or directory_text", MemberHostSchemaVersion)
			}
			kinds[vector.Expect.Valid] = true
			value, err := ValidateJSON(MemberHostSchemaVersion, "seat_streams", "engine", vector.Message)
			if err != nil {
				t.Fatalf("the message is refused: %v", err)
			}
			message := *value.(*SeatStreams)
			data := []byte{}
			if vector.DirectoryText != nil {
				data = []byte(*vector.DirectoryText)
			} else if data, err = JCS(vector.Directory); err != nil {
				t.Fatal(err)
			}
			directory, issues := SeatDirectoryIssues(message, data)
			if vector.Expect.Valid {
				if len(issues) > 0 {
					t.Fatalf("expected valid, got %+v", issues)
				}
				if directory == nil || directory.RunID != message.RunID || directory.Epoch != message.Epoch {
					t.Fatalf("the valid directory is not the message's: %+v", directory)
				}
				return
			}
			if len(issues) == 0 {
				t.Fatal("expected invalid_value, got valid")
			}
			var expected []string
			var single string
			if json.Unmarshal(vector.Expect.Path, &single) == nil {
				expected = []string{single}
			} else if err := json.Unmarshal(vector.Expect.Path, &expected); err != nil {
				t.Fatalf("expect.path: %v", err)
			}
			actual := []string{}
			for _, issue := range issues {
				if issue.Code != InvalidValue {
					t.Fatalf("expected only invalid_value, got %+v", issues)
				}
				actual = append(actual, issue.Path)
			}
			if !reflect.DeepEqual(uniqueSorted(actual), uniqueSorted(expected)) {
				t.Fatalf("expected invalid_value at %q, got %+v", uniqueSorted(expected), issues)
			}
		})
	}
	if !kinds[true] || !kinds[false] {
		t.Fatal("seat directory vectors: a valid and an invalid one at least")
	}
}

func TestSeatDirectoryZodPaths(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "distributed-run-v1", "directory", "seat", "pipeline.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Message   json.RawMessage `json:"message"`
		Directory map[string]any  `json:"directory"`
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	value, err := ValidateJSON(MemberHostSchemaVersion, "seat_streams", "engine", vector.Message)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		name   string
		change func(directory map[string]any)
		paths  []string
		issues int
	}{
		{"unknown keys", func(directory map[string]any) {
			seat := directory["seats"].([]any)[0].(map[string]any)
			seat["extra"], seat["other"] = true, 1
			directory["more"] = "x"
		}, []string{"directory", "directory.seats.0"}, 2},
		{"a range of three entries", func(directory map[string]any) {
			directory["seats"].([]any)[1].(map[string]any)["range"] = []any{9, 4, 12}
		}, []string{"directory.seats.1.range"}, 2},
	} {
		t.Run(check.name, func(t *testing.T) {
			var directory map[string]any
			data, _ := json.Marshal(vector.Directory)
			_ = json.Unmarshal(data, &directory)
			check.change(directory)
			changed, _ := json.Marshal(directory)
			data, err := JCS(changed)
			if err != nil {
				t.Fatal(err)
			}
			message := *value.(*SeatStreams)
			sum := sha256.Sum256(data)
			message.Directory.SHA256, message.Directory.SizeBytes = hex.EncodeToString(sum[:]), int64(len(data))
			_, issues := SeatDirectoryIssues(message, data)
			paths := []string{}
			for _, issue := range issues {
				paths = append(paths, issue.Path)
			}
			if !reflect.DeepEqual(uniqueSorted(paths), check.paths) || len(issues) != check.issues {
				t.Fatalf("issues %+v, want %d at %q", issues, check.issues, check.paths)
			}
		})
	}
}
