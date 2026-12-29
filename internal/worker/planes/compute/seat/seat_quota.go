package seat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	scratchQuotaInterval = 5 * time.Second

	scratchQuotaWalkFactor  = 10
	scratchQuotaMaxInterval = 30 * time.Second

	scratchQuotaSlackBytes   = 64 << 20
	scratchQuotaSlackDivisor = 20

	scratchQuotaEntryBytes = 4096

	scratchQuotaMaxEntries = 2_000_000
	scratchQuotaMaxDepth   = 128
	scratchQuotaWalkBudget = 20 * time.Second

	scratchQuotaParallelWalks = 2

	scratchQuotaReason = "scratch_quota_exceeded"

	scratchQuotaReadBatch = 1024
)

var scratchWalks = make(chan struct{}, scratchQuotaParallelWalks)

type scratchQuota struct {
	interval   time.Duration
	slackBytes int64

	noSlack    bool
	maxEntries int
	walkBudget time.Duration
}

func (q scratchQuota) limit(scratch int64) int64 {
	if scratch <= 0 {
		return 0
	}
	if q.noSlack {
		return scratch
	}
	slack := q.slackBytes
	if slack <= 0 {
		slack = scratchQuotaSlackBytes
	}
	return scratch + max(slack, scratch/scratchQuotaSlackDivisor)
}

func (s *seatHost) scratchLimit() int64 {
	return s.quota.limit(s.spec.Resources.ScratchBytes)
}

func (q scratchQuota) every() time.Duration {
	if q.interval > 0 {
		return q.interval
	}
	return scratchQuotaInterval
}

func (q scratchQuota) measure(limit int64) *scratchMeasure {
	entries, budget := q.maxEntries, q.walkBudget
	if entries <= 0 {
		entries = scratchQuotaMaxEntries
	}
	if budget <= 0 {
		budget = scratchQuotaWalkBudget
	}
	return &scratchMeasure{limit: limit, maxEntries: entries, deadline: time.Now().Add(budget), budget: budget, seen: map[fileID]bool{}}
}

type fileID struct{ device, inode uint64 }

type scratchMeasure struct {
	limit      int64
	maxEntries int
	deadline   time.Time
	budget     time.Duration

	used    int64
	entries int
	seen    map[fileID]bool

	unmeasured string

	err error
}

func (m *scratchMeasure) over() bool { return m.used > m.limit || m.unmeasured != "" }

func (m *scratchMeasure) charge(bytes int64, linked bool, id fileID) {
	m.entries++
	if m.entries > m.maxEntries {
		m.fail("the seat's folders hold more than %d entries", m.maxEntries)
	}
	if m.entries%scratchQuotaReadBatch == 0 && time.Now().After(m.deadline) {
		m.fail("measuring the seat's folders takes more than %s", m.budget)
	}
	if linked {
		if m.seen[id] {
			return
		}
		m.seen[id] = true
	}
	m.used += max(bytes, scratchQuotaEntryBytes)
}

func (m *scratchMeasure) fail(format string, args ...any) {
	if m.unmeasured == "" {
		m.unmeasured = fmt.Sprintf(format, args...)
	}
}

func (m *scratchMeasure) note(err error) {
	if m.err == nil {
		m.err = err
	}
}

type stagedInputs struct {
	mu    sync.Mutex
	files map[fileID]int64
}

func stagedAllowance(size int64) int64 {
	return (size + scratchQuotaEntryBytes - 1) / scratchQuotaEntryBytes * scratchQuotaEntryBytes
}

func (s *seatHost) stageInput(id fileID, size int64) (release func()) {
	s.staged.mu.Lock()
	if s.staged.files == nil {
		s.staged.files = map[fileID]int64{}
	}
	s.staged.files[id] = size
	s.staged.mu.Unlock()
	return func() {
		s.staged.mu.Lock()
		delete(s.staged.files, id)
		s.staged.mu.Unlock()
	}
}

func (s *seatHost) stagedInput(id fileID) (int64, bool) {
	s.staged.mu.Lock()
	defer s.staged.mu.Unlock()
	size, ok := s.staged.files[id]
	return size, ok
}

func (s *seatHost) copyStagedInput(source, target string, releases *[]func()) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	if created, err := output.Stat(); err == nil {
		if id, ok := scratchFileID(created); ok {
			*releases = append(*releases, s.stageInput(id, info.Size()))
		}
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		return fmt.Errorf("copy input: %w", err)
	}
	return output.Close()
}

var (
	serveStateServices = filepath.Join("serve", "serve", "services")
	serveStateCache    = filepath.Join("serve", "serve", "cache")
)

func (s *seatHost) scratchRoots() []string {
	roots := []string{s.workspace}
	entries, _ := os.ReadDir(s.directory)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "invocation-") {
			roots = append(roots, filepath.Join(s.directory, entry.Name()))
		}
	}
	if s.seat.Serve != nil {
		roots = append(roots, filepath.Join(s.directory, serveStateServices), filepath.Join(s.directory, serveStateCache))
	}
	return roots
}

func (s *seatHost) measureScratch(ctx context.Context, limit int64) (*scratchMeasure, bool) {
	select {
	case scratchWalks <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	defer func() { <-scratchWalks }()
	measure := s.quota.measure(limit)
	for _, root := range s.scratchRoots() {
		if measure.over() {
			break
		}
		walkScratch(root, measure, s.stagedInput)
	}
	return measure, true
}

func (s *seatHost) watchScratch(ctx context.Context) {
	limit := s.scratchLimit()
	if limit <= 0 {
		return
	}

	wait := s.quota.every() + rand.N(s.quota.every())
	logged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-time.After(wait):
		}
		started := time.Now()
		measure, ok := s.measureScratch(ctx, limit)
		if !ok {
			return
		}
		wait = min(max(s.quota.every(), scratchQuotaWalkFactor*time.Since(started)), scratchQuotaMaxInterval)
		if measure.err != nil && !logged {

			logged = true
			log.Printf("run seat %s: measure the scratch: %v", s.seat.SeatID, measure.err)
		}
		if !measure.over() {
			continue
		}
		detail := fmt.Sprintf("%s: the seat's folders use more than %d bytes, its scratch_bytes %d plus slack",
			scratchQuotaReason, limit, s.spec.Resources.ScratchBytes)
		if measure.unmeasured != "" {
			detail = fmt.Sprintf("%s: %s, so its scratch_bytes %d cannot be enforced", scratchQuotaReason, measure.unmeasured,
				s.spec.Resources.ScratchBytes)
		}
		s.exceedScratch(ctx, failf("sandbox_failed", false, "%s", detail))
		return
	}
}

func (s *seatHost) exceedScratch(ctx context.Context, failure *seatFailure) {
	select {
	case <-s.done:
		return
	default:
	}
	if ctx.Err() != nil {
		return
	}
	log.Printf("run seat %s: %s", s.seat.SeatID, failure.Error())
	s.lifetime.fail(ctx, failure)
	if !runsContainers(s.seat) {
		return
	}
	if err := s.actions.RemoveWorkloadContainers(context.WithoutCancel(ctx), s.spec.WorkloadID, s.spec.AttemptID); err != nil {
		log.Printf("run seat %s: remove the containers over the scratch quota: %v", s.seat.SeatID, err)
	}
}
