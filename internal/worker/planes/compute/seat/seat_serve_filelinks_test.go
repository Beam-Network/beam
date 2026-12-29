package seat

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestServeSeatFileLinksReachPublicAddressesOnly(t *testing.T) {
	host := &seatHost{actions: &computehost.Handler{}, directory: t.TempDir(),
		seat: runseat.Seat{SeatID: "seat_links", AttemptID: "att_links"}}
	options := (&seatServe{host: host}).managerOptions(t.TempDir(), "docker")
	if options.FileClient == nil {
		t.Fatal("the runner has no file client: it refuses every file link")
	}
	var reached atomic.Bool
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	t.Cleanup(local.Close)
	for _, target := range []string{local.URL + "/input", "https://10.20.30.40/staging/gen_x", "https://192.168.1.5/inputs/inp_x",
		"https://169.254.169.254/latest/meta-data", "https://[::1]:8443/staging/gen_x"} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader([]byte("png")))
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			response, err := options.FileClient.Do(request)
			cancel()
			if err == nil {
				response.Body.Close()
				t.Fatalf("%s %s answered %d: a non-public address was dialed", method, target, response.StatusCode)
			}
			if !strings.Contains(err.Error(), "not public") {
				t.Fatalf("%s %s: %v, want the address refused as not public", method, target, err)
			}
		}
	}
	if reached.Load() {
		t.Fatal("the loopback server got a request")
	}
}
