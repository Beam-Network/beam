package sfu

import (
	"bytes"
	"context"
	"net"
	"regexp"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

var executionLabels = regexp.MustCompile(`"beam_execution":"([^"]*)"`)

func muxReaderLabels(t *testing.T) []string {
	t.Helper()
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, record := range strings.Split(profile.String(), "\n\n") {
		if !strings.Contains(record, "connWorker") {
			continue
		}
		label := ""
		if match := executionLabels.FindStringSubmatch(record); match != nil {
			label = match[1]
		}
		labels = append(labels, label)
	}
	return labels
}

func awaitMuxReaders(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		labels := muxReaderLabels(t)
		if len(labels) == want || time.Now().After(deadline) {
			return labels
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func freeUDPPort(t *testing.T) uint16 {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return uint16(conn.LocalAddr().(*net.UDPAddr).Port)
}

func TestTheSharedUDPMuxReaderCarriesNoExecutionLabel(t *testing.T) {
	for name, bindInExecution := range map[string]bool{"eager": false, "lazy from an execution": true} {
		t.Run(name, func(t *testing.T) {
			port := freeUDPPort(t)
			factory, err := NewAPIFactory(Network{UDPPortMin: port, UDPPortMax: port})
			if err != nil {
				t.Fatal(err)
			}
			awaitMuxReaders(t, 0)
			defer func() {
				_ = factory.Close()
				awaitMuxReaders(t, 0)
			}()
			bind := func(context.Context) {
				if bindInExecution {
					if _, err := factory.Upstream(false); err != nil {
						t.Error(err)
					}
				} else if err := factory.Bind(); err != nil {
					t.Error(err)
				}
			}
			if bindInExecution {
				pprof.Do(context.Background(), pprof.Labels("beam_execution", "7"), bind)
			} else {
				bind(context.Background())
			}
			labels := awaitMuxReaders(t, 1)
			if len(labels) != 1 {
				t.Fatalf("%d mux reader goroutines run, want 1", len(labels))
			}
			if labels[0] != "" {
				t.Fatalf("the mux's reader carries execution %q's label", labels[0])
			}
		})
	}
}

func TestBindWithoutAPortRangeBindsNothing(t *testing.T) {
	factory, err := NewAPIFactory(Network{})
	if err != nil {
		t.Fatal(err)
	}
	if err := factory.Bind(); err != nil {
		t.Fatal(err)
	}
	if factory.mux != nil {
		t.Fatal("a mux was bound without a port range")
	}
}

func TestAFailedBindBindsOnFirstUseLater(t *testing.T) {
	taken, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(taken.LocalAddr().(*net.UDPAddr).Port)
	factory, err := NewAPIFactory(Network{UDPPortMin: port, UDPPortMax: port})
	if err != nil {
		t.Fatal(err)
	}
	defer factory.Close()
	if err := factory.Bind(); err == nil {
		t.Fatal("the mux bound a taken port")
	}
	_ = taken.Close()
	if _, err := factory.Upstream(false); err != nil {
		t.Fatalf("the mux did not bind on first use: %v", err)
	}
	if factory.mux == nil {
		t.Fatal("no mux after the first use")
	}
}
