//go:build unix

package runs

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	computelanes "github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func loopbackDirectories() *computelanes.SeatDirectories {
	return computelanes.NewSeatDirectories(nil, []string{"127.0.0.1"})
}

func seatDirectory(t *testing.T, runID string, directory any) (map[string]any, []byte) {
	t.Helper()
	data, err := runcontrol.JCS(mustJSON(t, directory))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	path := "/runs/" + runID + "/directories/" + digest
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != path || request.URL.Query().Get("token") != "directory-token" {
			http.NotFound(response, request)
			return
		}
		response.Header().Set("Content-Type", runcontrol.DirectoryMediaType)
		_, _ = response.Write(data)
	}))
	t.Cleanup(server.Close)
	return map[string]any{"sha256": digest, "size_bytes": len(data), "media_type": runcontrol.DirectoryMediaType,
		"url": server.URL + path + "?token=directory-token"}, data
}
