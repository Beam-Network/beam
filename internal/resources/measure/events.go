package measure

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type engineEvent struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	Action     string            `json:"Action"`
	Attributes map[string]string `json:"Attributes"`
	Actor      struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

func (s *Sampler) watchOOM(ctx context.Context) {
	backoff := 30 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := s.followOOMEvents(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 5*time.Minute {
			backoff = 30 * time.Second
		}
		s.mu.Lock()
		s.logOnce("events", "usage: container engine oom events stopped: %v; retrying in %s", err, backoff)
		s.mu.Unlock()
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, 10*time.Minute)
	}
}

func (s *Sampler) followOOMEvents(ctx context.Context) error {
	command := exec.CommandContext(ctx, s.config.Engine, "events", "--filter", "event=oom", "--format", "{{json .}}")
	stdout, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	command.Stderr = &limitedWriter{builder: &stderr, limit: 512}
	if err := command.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		var event engineEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		action := event.Action
		if action == "" {
			action = event.Status
		}
		if action != "oom" {
			continue
		}
		id, attributes := event.Actor.ID, event.Actor.Attributes
		if id == "" {
			id, attributes = event.ID, event.Attributes
		}
		if id != "" {
			s.recordOOM(id, attributes, time.Now())
		}
	}
	err = command.Wait()
	if detail := strings.TrimSpace(stderr.String()); detail != "" {
		return fmt.Errorf("%v: %s", err, detail)
	}
	return err
}

func (s *Sampler) recordOOM(id string, attributes map[string]string, now time.Time) {
	var workloads []Workload
	if s.config.Workloads != nil {
		workloads = s.config.Workloads()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tracked := s.containers[id]
	if tracked == nil {
		key, ok := indexWorkloads(workloads).resolve(attributes)
		if !ok {
			return
		}

		tracked = &container{id: id, key: key, goneAt: now}
		s.containers[id] = tracked
	}
	tracked.oomEvents++
	s.attemptOf(tracked.key).lastSeen = now
}

type limitedWriter struct {
	builder *strings.Builder
	limit   int
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if room := w.limit - w.builder.Len(); room > 0 {
		w.builder.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}
