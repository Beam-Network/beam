package shared

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

var executionLabel = regexp.MustCompile(`"beam_execution":"([^"]*)"`)

func labelsOf(t *testing.T, function string) []string {
	t.Helper()
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, record := range strings.Split(profile.String(), "\n\n") {
		if !strings.Contains(record, function) {
			continue
		}
		label := ""
		if match := executionLabel.FindStringSubmatch(record); match != nil {
			label = match[1]
		}
		labels = append(labels, label)
	}
	return labels
}

func TestTransportDialLeavesPooledConnectionsUnlabelled(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "http1"
		if http2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok")
			}))
			server.EnableHTTP2 = http2
			server.StartTLS()
			defer server.Close()
			base := server.Client().Transport.(*http.Transport)
			transport := &http.Transport{TLSClientConfig: base.TLSClientConfig, ForceAttemptHTTP2: http2,
				DialContext: TransportDial((&net.Dialer{Timeout: 5 * time.Second}).DialContext)}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			pprof.Do(context.Background(), pprof.Labels("beam_execution", "7"), func(ctx context.Context) {
				request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if http2 != (response.ProtoMajor == 2) {
					t.Fatalf("protocol %s", response.Proto)
				}
				kept := make(chan []string, 1)
				go func() { kept <- labelsOf(t, "shared.TestTransportDialLeavesPooledConnectionsUnlabelled") }()
				for _, label := range <-kept {
					if label != "" && label != "7" {
						t.Fatalf("the requester's label changed to %q", label)
					}
				}
			})
			loops := append(labelsOf(t, "persistConn).readLoop"), labelsOf(t, "persistConn).writeLoop")...)
			loops = append(loops, labelsOf(t, "ClientConn).readLoop")...)
			if len(loops) == 0 {
				t.Fatal("no pooled connection runs")
			}
			for _, label := range loops {
				if label != "" {
					t.Fatalf("a pooled connection's loop carries execution %q's label", label)
				}
			}
		})
	}
}

func TestDoRaisesAPanicAgainAndKeepsTheCallersLabels(t *testing.T) {
	pprof.Do(context.Background(), pprof.Labels("beam_execution", "3"), func(context.Context) {
		func() {
			defer func() {
				if recover() != "boom" {
					t.Error("the panic was not raised again")
				}
			}()
			Do(func() { panic("boom") })
		}()
		seen := make(chan []string, 1)
		go func() { seen <- labelsOf(t, "shared.TestDoRaisesAPanicAgainAndKeepsTheCallersLabels.func1.2") }()
		if labels := <-seen; len(labels) != 1 || labels[0] != "3" {
			t.Fatalf("the caller's goroutines carry %v, want its label 3", labels)
		}
	})
}
