package contracts

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRoomMediaVectors(t *testing.T) {
	root := filepath.Join("testdata", "room-media")
	sums, err := os.Open(filepath.Join(root, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	defer sums.Close()
	listed := map[string]bool{}
	scanner := bufio.NewScanner(sums)
	for scanner.Scan() {
		want, name, ok := strings.Cut(scanner.Text(), "  ")
		if !ok {
			t.Fatalf("malformed SHA256SUMS line %q", scanner.Text())
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != want {
			t.Fatalf("%s differs from its SHA256SUMS entry: re-vendor the room-media vectors", name)
		}
		listed[name] = true
	}

	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	checked := 0
	for _, kind := range []string{"valid", "invalid"} {
		files, err := filepath.Glob(filepath.Join(root, kind, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no %s room-media vectors", kind)
		}
		for _, file := range files {
			name := kind + "/" + filepath.Base(file)
			if !listed[name] {
				t.Fatalf("%s is not in SHA256SUMS", name)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector struct {
				Schema      string          `json:"schema"`
				Message     string          `json:"message"`
				Description string          `json:"description"`
				Payload     json.RawMessage `json:"payload"`
				Expect      struct {
					Valid bool   `json:"valid"`
					Path  string `json:"path"`
				} `json:"expect"`
			}
			if err := json.Unmarshal(data, &vector); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			err = ValidateRoomMediaMessage(vector.Message, vector.Payload, now)
			switch {
			case vector.Expect.Valid && err != nil:
				t.Errorf("%s (%s): refused: %v", name, vector.Description, err)
			case !vector.Expect.Valid && err == nil:
				t.Errorf("%s (%s): accepted, want refused at %s", name, vector.Description, vector.Expect.Path)
			case !vector.Expect.Valid:
				var issue *MediaNodeIssue
				if !errors.As(err, &issue) || issue.Path != vector.Expect.Path {
					t.Errorf("%s (%s): refused with %v, want the path %s", name, vector.Description, err, vector.Expect.Path)
				}
			}
			checked++
		}
	}
	if checked != len(listed) {
		t.Fatalf("checked %d vectors, SHA256SUMS lists %d", checked, len(listed))
	}
	t.Logf("room-media vectors: %d checked", checked)
}
