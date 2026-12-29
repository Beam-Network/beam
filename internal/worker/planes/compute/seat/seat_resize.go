package seat

import (
	"context"
	"encoding/json"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/resources/measure"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const seatResizeTimeout = 30 * time.Second

func (s *seatHost) countCall() {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
}

func (s *seatHost) resize(ctx context.Context, resize runseat.SeatResize) {
	if s.seat.Serve == nil {
		log.Printf("run seat %s: seat_resize ignored: only serve seats are right-sized", s.seat.SeatID)
		return
	}
	if resize.CPUMillis <= 0 || resize.MemoryBytes <= 0 || resize.MemoryLimitBytes < max(resize.MemoryBytes, 16<<20) || resize.CPULimitMillis <= 0 {
		log.Printf("run seat %s: seat_resize ignored: %+v is not a request and its limits", s.seat.SeatID, resize)
		return
	}
	encoded, _ := json.Marshal(domain.Reservation{CPUMillis: resize.CPUMillis, MemoryBytes: resize.MemoryBytes})
	s.mu.Lock()
	s.reservation = string(encoded)
	s.lastReport = time.Time{}
	s.mu.Unlock()
	s.report(ctx, true)
	s.queueLimits(resize)
}

func (s *seatHost) queueLimits(resize runseat.SeatResize) {
	s.mu.Lock()
	s.limitsPending = &resize
	running := s.limitsRunning
	s.limitsRunning = true
	s.mu.Unlock()
	if running {
		return
	}
	go func() {
		for {
			s.mu.Lock()
			next := s.limitsPending
			s.limitsPending = nil
			if next == nil {
				s.limitsRunning = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			s.updateLimits(next.MemoryLimitBytes, next.CPULimitMillis)
		}
	}()
}

func (s *seatHost) updateLimits(memoryBytes, cpuMillis int64) {
	engine, err := ociEngineBinary(s.actions.Config.OCIBinary)
	if err != nil {
		log.Printf("run seat %s: limits not updated: %v", s.seat.SeatID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), seatResizeTimeout)
	defer cancel()
	listed, err := exec.CommandContext(ctx, engine, "ps", "--quiet",
		"--filter", "label="+measure.ServeAgentLabel+"="+computehost.LabelSafe(s.seat.AttemptID)).Output()
	if err != nil {
		log.Printf("run seat %s: limits not updated: list its containers: %v", s.seat.SeatID, err)
		return
	}
	cpus := strconv.FormatFloat(float64(cpuMillis)/1000, 'f', 3, 64)
	memory := strconv.FormatInt(memoryBytes, 10)
	for _, id := range strings.Fields(string(listed)) {
		output, err := exec.CommandContext(ctx, engine, "update", "--memory="+memory, "--memory-swap="+memory, "--cpus="+cpus, id).CombinedOutput()
		if err != nil {
			log.Printf("run seat %s: limits of container %s not updated: %v: %s", s.seat.SeatID, id, err, strings.TrimSpace(string(output)))
		}
	}
}
