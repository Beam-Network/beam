package runs

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

func acceptedLines(output *bytes.Buffer) []string {
	var lines []string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, "AR accepted the action capability") {
			lines = append(lines, line)
		}
	}
	output.Reset()
	return lines
}

func TestAcceptedCapabilityIsLoggedOncePerChange(t *testing.T) {
	var output bytes.Buffer
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(&output)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })

	mib := int64(1 << 20)
	capability := actionrun.ActionCapability{
		Features: []string{"action.exchange", "run.seat", "run.serve", "run.streams", actionrun.FeatureRunSeatShared, actionrun.FeatureRunServeHead},
		Workers:  []actionrun.WorkerCapability{},
		Capacity: &actionrun.CapacitySummary{
			Workers:  actionrun.CapacityWorkers{Available: 1, Idle: 1},
			Features: []string{"run.seat", "run.serve", "run.streams", "run.serve.head"},
			Ceiling:  actionrun.CapacityCeiling{Memory: 0.8, VRAM: 0.8, Scratch: 0.9, CPU: 0.8},
			Totals: actionrun.CapacityTotals{
				CPUMillis:   actionrun.CapacityTotal{Declared: 2000, Budget: 1600, Free: 1600},
				MemoryBytes: actionrun.CapacityTotal{Declared: 2892 * mib, Budget: 2313 * mib, Free: 2313 * mib},
			},
			Health: &actionrun.CapacityHealth{Min: 1, Mean: 1},
		},
	}
	a := &ActionConnector{}
	a.logAccepted(capability)
	lines := acceptedLines(&output)
	if len(lines) != 1 {
		t.Fatalf("first acceptance logged %d lines", len(lines))
	}
	t.Log(lines[0])
	for _, want := range []string{"features action.exchange,run.seat,run.serve,run.streams,run.seat.shared,run.serve.head",
		"capacity summary: 1 Workers (Worker features run.seat,run.serve,run.streams,run.serve.head), 1 idle",
		"ceiling memory=0.8 vram=0.8 scratch=0.9 cpu=0.8", "cpu_millis 2000/1600/1600", "memory_bytes 3032481792/2425356288/2425356288",
		"health min=1.00 mean=1.00"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("line %q lacks %q", lines[0], want)
		}
	}

	a.logAccepted(capability)
	if lines := acceptedLines(&output); len(lines) != 0 {
		t.Fatalf("an unchanged heartbeat logged %v", lines)
	}

	for name, change := range map[string]func(*actionrun.ActionCapability){
		"features": func(c *actionrun.ActionCapability) { c.Features = c.Features[:len(c.Features)-1] },
		"ceiling":  func(c *actionrun.ActionCapability) { c.Capacity.Ceiling.Memory = 1 },
		"declared": func(c *actionrun.ActionCapability) { c.Capacity.Totals.MemoryBytes.Declared = 5000 * mib },
		"workers":  func(c *actionrun.ActionCapability) { c.Capacity.Workers.Available = 2 },
		"room": func(c *actionrun.ActionCapability) {
			c.Capacity.Workers.Idle = 0
			c.Capacity.Totals.MemoryBytes.Free = 1024 * mib
		},
		"health": func(c *actionrun.ActionCapability) {

			c.Capacity.Health = &actionrun.CapacityHealth{Min: 0.75, Mean: 0.75}
			c.Capacity.Totals.MemoryBytes.Budget, c.Capacity.Totals.MemoryBytes.Free = 1734*mib, 1734*mib
		},
	} {
		changed := capability
		summary := *capability.Capacity
		changed.Capacity = &summary
		changed.Features = append([]string{}, capability.Features...)
		change(&changed)
		a.logAccepted(changed)
		a.logAccepted(changed)
		if lines := acceptedLines(&output); len(lines) != 1 {
			t.Fatalf("a change of %s logged %d lines", name, len(lines))
		}
		if name == "health" && !strings.Contains(acceptedCapability(changed), "health min=0.75 mean=0.75") {
			t.Fatalf("health is not in the line: %s", acceptedCapability(changed))
		}
		a.logAccepted(capability)
		acceptedLines(&output)
	}

	a.acceptedLogged = ""
	a.logAccepted(capability)
	if lines := acceptedLines(&output); len(lines) != 1 {
		t.Fatalf("a new session logged %d lines", len(lines))
	}

	legacy := actionrun.ActionCapability{Features: []string{"action.exchange", "run.seat"}, Workers: []actionrun.WorkerCapability{{WorkerID: "w1"}}}
	a.logAccepted(legacy)
	a.logAccepted(legacy)
	if lines := acceptedLines(&output); len(lines) != 1 || !strings.Contains(lines[0], "no capacity summary, 1 Workers listed") {
		t.Fatalf("legacy capability: %v", lines)
	}
}
