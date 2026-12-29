package modelserve

import (
	"sync"
	"time"
)

type PreviewDisplay interface {
	DisplayAllowed() bool

	RecordView(dataset string, version int64, viewID string) error
}

func LiveViewID(jobID string) string { return "live:" + jobID }

type jobProgressRelay struct {
	m            *Manager
	jobID        string
	operation    Operation
	confidential bool

	previews bool
	display  PreviewDisplay
	emit     func(map[string]any)

	mu sync.Mutex

	counts, known *ProgressFrame
	preview       *JobPreview
	seq, ticks    int
	relayed       bool
	refused       bool
}

func (m *Manager) newJobProgressRelay(jobID string, operation Operation, confidential bool, emit func(map[string]any)) *jobProgressRelay {
	relay := &jobProgressRelay{m: m, jobID: jobID, operation: operation, confidential: confidential, emit: emit}
	relay.display, _ = m.data.(PreviewDisplay)
	declared := operation.Progress != nil && operation.Progress.Preview != nil
	relay.previews = declared
	if declared && confidential && (relay.display == nil || !relay.display.DisplayAllowed()) {
		relay.previews = false
		m.logf("model service job %s: live previews of confidential inputs are not relayed (no display allowed from this machine)", jobID)
	}
	return relay
}

func (relay *jobProgressRelay) interval() time.Duration {
	if relay.previews {
		return JobPreviewInterval
	}
	return DeltaInterval
}

func (relay *jobProgressRelay) countTicks() int {
	if relay.previews {
		return int(DeltaInterval / JobPreviewInterval)
	}
	return 1
}

func (relay *jobProgressRelay) take(update *ProgressFrame) {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	counts := *update
	counts.Preview = nil
	relay.counts, relay.known = &counts, &counts
	if update.Preview == nil {
		return
	}
	if err := relay.operation.PreviewIssue(*update.Preview); err != nil {
		if !relay.refused {
			relay.refused = true
			relay.m.logf("model service job %s: a preview is dropped: %v", relay.jobID, err)
		}
		return
	}
	if relay.previews {
		preview := *update.Preview
		relay.preview = &preview
	}
}

func (relay *jobProgressRelay) flush(final bool) {
	relay.mu.Lock()
	relay.ticks++
	sendCounts := relay.counts != nil && (final || relay.ticks%relay.countTicks() == 0)
	if relay.preview == nil && !sendCounts {
		relay.mu.Unlock()
		return
	}
	relay.seq++
	value := map[string]any{"jobId": relay.jobID, "seq": relay.seq}
	if counts := relay.known; counts != nil {
		if counts.Fraction != nil {
			value["fraction"] = *counts.Fraction
		}
		if counts.Done != nil {
			value["done"] = *counts.Done
		}
		if counts.Total != nil {
			value["total"] = *counts.Total
		}
		if counts.Message != "" {
			value["message"] = counts.Message
		}
	}
	first := false
	if preview := relay.preview; preview != nil {
		value["preview"] = map[string]any{"mediaType": preview.MediaType, "data": preview.Data}
		first = !relay.relayed
		relay.relayed = true
	}
	relay.counts, relay.preview = nil, nil
	relay.mu.Unlock()
	if first && relay.confidential {
		relay.m.logf("model service job %s: live previews of confidential inputs displayed in Studio (view %s)", relay.jobID, LiveViewID(relay.jobID))
	}
	if relay.emit != nil {
		relay.emit(value)
	}
}

func (relay *jobProgressRelay) recordView(refs map[string]FileRef) {
	relay.mu.Lock()
	relayed := relay.relayed
	relay.mu.Unlock()
	if !relayed || !relay.confidential || relay.display == nil {
		return
	}
	for _, field := range sortedNames(refs) {
		ref := refs[field]
		if ref.Kind != "dataset" || ref.Version == nil {
			continue
		}
		if err := relay.display.RecordView(ref.Dataset, *ref.Version, LiveViewID(relay.jobID)); err != nil {
			relay.m.logf("model service job %s: the live view cannot be logged in %s v%d's audit: %v", relay.jobID, ref.Dataset, *ref.Version, err)
		}
		return
	}
}
