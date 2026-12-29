package runs

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

func TestWorkerHealthChangesAreLoggedBothWays(t *testing.T) {
	var output bytes.Buffer
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(&output)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	lines := func() []string {
		var found []string
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.HasPrefix(line, "Worker worker_6 health ") {
				found = append(found, line)
			}
		}
		output.Reset()
		return found
	}

	tuning := DefaultCapacityTuning()
	start := time.Now()
	health := newWorkerHealth(start, start)
	health.incident("worker_6", "memory pressure", start, tuning)
	if got := lines(); len(got) != 1 || got[0] != "Worker worker_6 health 1.00 -> 0.75: memory pressure" {
		t.Fatalf("drop: %q", got)
	}
	if health.recover("worker_6", start.Add(30*time.Minute), tuning) || len(lines()) != 0 {
		t.Fatal("h rose before a stable period")
	}
	at := start.Add(61 * time.Minute)
	if !health.recover("worker_6", at, tuning) {
		t.Fatal("h did not rise after a stable period")
	}
	if got := lines(); len(got) != 1 || got[0] != "Worker worker_6 health 0.75 -> 0.80: stable" {
		t.Fatalf("rise: %q", got)
	}
	if health.recover("worker_6", at.Add(time.Minute), tuning) || len(lines()) != 0 {
		t.Fatal("h rose twice within one stable period")
	}
	steps := 0
	for health.h < 1 {
		at = at.Add(61 * time.Minute)
		if !health.recover("worker_6", at, tuning) {
			t.Fatalf("h stuck at %.2f", health.h)
		}
		steps++
	}
	if got := lines(); len(got) != steps || got[len(got)-1] != "Worker worker_6 health 0.95 -> 1.00: stable" {
		t.Fatalf("%d steps logged %q", steps, got)
	}
	if health.recover("worker_6", at.Add(2*time.Hour), tuning) || len(lines()) != 0 {
		t.Fatal("h above 1 or a line without a change")
	}
}
