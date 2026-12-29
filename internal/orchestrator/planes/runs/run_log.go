package runs

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type runEntry struct {
	item     runcontrol.AppendItem
	kind     string
	seatKey  string
	notAfter time.Time
	retryAt  time.Time

	solo bool

	seat          runSeat
	discriminator string
	payload       json.RawMessage
	epoch         int64

	stale bool

	id        string
	persisted bool
}

var runEntryRetention = 10 * time.Minute

const runRelayBudget = 900 << 10

func runEntryID(seat runSeat, kind, discriminator string) string {
	sum := sha256.Sum256([]byte(seat.runID + "\n" + seat.seatID + "\n" + seat.attemptID + "\n" + kind + "\n" + discriminator))
	return "ent_" + hex.EncodeToString(sum[:16])
}

func (r *RunConnector) appendEntry(seat runSeat, kind, discriminator string, payload any) {
	if err := r.signEntry(seat, kind, discriminator, payload, nil); err != nil {
		log.Printf("drop %s of seat %s: %v", kind, seat.seatID, err)
	}
}

func (r *RunConnector) signEntry(seat runSeat, kind, discriminator string, payload any, inOutbox func()) error {
	if seat.start == nil {
		return errors.New("the seat has not started")
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	now := time.Now()

	authored := now
	if at, err := time.Parse(time.RFC3339Nano, seat.eventAt); err == nil && !at.After(now) && now.Sub(at) < runEntryRetention {
		authored = at
	}
	id := runEntryID(seat, kind, discriminator)
	r.mu.Lock()
	epoch := max(r.epochs[seat.runID], seat.start.Epoch)
	waiting := r.store != nil && slices.ContainsFunc(r.outbox[seat.runID], func(entry *runEntry) bool { return entry.id == id })
	if waiting && inOutbox != nil {
		inOutbox()
	}
	r.mu.Unlock()
	if waiting {

		return nil
	}
	entry := &runEntry{id: id, kind: kind, seatKey: runSeatKey(seat.runID, seat.seatID), notAfter: now.Add(runEntryRetention),
		seat: seat, discriminator: discriminator, payload: encoded}
	if err := r.sign(entry, epoch, authored); err != nil {
		return err
	}
	r.mu.Lock()
	r.outbox[seat.runID] = append(r.outbox[seat.runID], entry)
	if current, ok := r.seats[entry.seatKey]; ok && current.attemptID == seat.attemptID {
		current.lastEntryAt = now
	}
	if inOutbox != nil {
		inOutbox()
	}
	r.mu.Unlock()
	if r.entryQueued != nil {
		r.entryQueued()
	}
	return nil
}

func (r *RunConnector) sign(entry *runEntry, epoch int64, now time.Time) error {
	seat := entry.seat
	body, err := runcontrol.EncodeEntry(runcontrol.Entry{SchemaVersion: runcontrol.RunLogSchemaVersion, RunID: seat.runID,
		PlanHash: seat.start.PlanHash, EntryID: runEntryID(seat, entry.kind, entry.discriminator),
		Author: runcontrol.Author{Kind: "orchestrator", SeatID: seat.seatID, Hotkey: seat.start.Holder.Hotkey, KeyID: r.keyID},
		Epoch:  epoch, AuthoredAt: timestamp(now), Kind: entry.kind, Payload: entry.payload})
	if err != nil {
		return err
	}
	entry.item, entry.epoch, entry.stale, entry.persisted = runcontrol.SignBody(body, r.key), epoch, false, false
	return nil
}

func (r *RunConnector) resignStale(runID string, epoch int64) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.outbox[runID] {
		if !entry.stale || entry.epoch >= epoch {
			continue
		}
		if err := r.sign(entry, epoch, now); err != nil {
			log.Printf("sign %s of seat %s again: %v", entry.kind, entry.seat.seatID, err)
			continue
		}
		entry.retryAt = now
	}
}

func (r *RunConnector) markStale(runID string, entries []*runEntry) {
	r.mu.Lock()
	for _, entry := range entries {
		entry.stale = true
	}
	epoch := r.epochs[runID]
	r.mu.Unlock()
	r.resignStale(runID, epoch)
}

var runReportWindow = 500 * time.Millisecond

type runReport struct {
	seat          runSeat
	discriminator string
	item          runcontrol.BatchedReport
}

type runReportBatch struct {
	key     string
	runID   string
	step    runcontrol.StepRef
	since   time.Time
	reports []runReport
}

func sameReport(a, b runReport) bool {
	return a.seat.seatID == b.seat.seatID && a.seat.attemptID == b.seat.attemptID && a.discriminator == b.discriminator
}

func (r *RunConnector) queueReport(seat runSeat, step runcontrol.StepRef, discriminator string, item runcontrol.BatchedReport) {
	key := seat.runID + "|" + step.Phase + "|" + strconv.FormatInt(step.Round, 10) + "|" + step.StepID
	report := runReport{seat: seat, discriminator: discriminator, item: item}
	r.mu.Lock()
	batch := r.reports[key]
	if batch == nil {
		batch = &runReportBatch{key: key, runID: seat.runID, step: step, since: time.Now()}
		r.reports[key] = batch
	}

	if !r.signedLocked(seat, reportKey(discriminator)) &&
		!slices.ContainsFunc(batch.reports, func(queued runReport) bool { return sameReport(queued, report) }) {
		batch.reports = append(batch.reports, report)
	}
	r.mu.Unlock()
}

func (r *RunConnector) flushReports() {
	type flush struct {
		batch   *runReportBatch
		reports []runReport
	}
	now := time.Now()
	var due []flush
	r.mu.Lock()
	for _, batch := range r.reports {
		if now.Sub(batch.since) >= runReportWindow || len(batch.reports) >= runcontrol.MaxBatchedReports {
			due = append(due, flush{batch: batch, reports: slices.Clone(batch.reports)})
		}
	}
	r.mu.Unlock()
	for _, flushed := range due {
		for start := 0; start < len(flushed.reports); start += runcontrol.MaxBatchedReports {
			r.signReports(flushed.batch, flushed.reports[start:min(start+runcontrol.MaxBatchedReports, len(flushed.reports))])
		}
		r.mu.Lock()
		r.unqueueReportsLocked(flushed.batch, flushed.reports)
		r.mu.Unlock()
	}
}

func (r *RunConnector) unqueueReportsLocked(batch *runReportBatch, reports []runReport) {
	batch.reports = slices.DeleteFunc(batch.reports, func(queued runReport) bool {
		return slices.ContainsFunc(reports, func(report runReport) bool { return sameReport(queued, report) })
	})
	if len(batch.reports) == 0 && r.reports[batch.key] == batch {
		delete(r.reports, batch.key)
	}
}

func (r *RunConnector) signReports(batch *runReportBatch, reports []runReport) {
	step := batch.step
	signed := func() { r.reportsSignedLocked(batch, reports) }
	if len(reports) == 1 {
		report := reports[0]
		item := report.item
		var kind string
		var payload any
		switch item.Kind {
		case runcontrol.EntryTaskCompleted:
			kind, payload = item.Kind, runcontrol.TaskCompleted{StepRef: step, InvocationID: item.InvocationID, SeatID: item.SeatID,
				Outputs: item.Outputs, Metrics: item.Metrics, Units: item.Units, WallSeconds: item.WallSeconds}
		case runcontrol.EntryTaskFailed:
			kind, payload = item.Kind, runcontrol.TaskFailed{StepRef: step, InvocationID: item.InvocationID, SeatID: item.SeatID,
				Failure: item.Failure, WallSeconds: item.WallSeconds}
		default:
			kind, payload = runcontrol.EntryContributionPublished, runcontrol.ContributionPublished{StepRef: step, SeatID: item.SeatID,
				Artifact: item.Artifact, Parts: item.Parts, BaseVersion: item.BaseVersion, Units: item.Units, Metrics: item.Metrics, GrantIDs: item.GrantIDs}
		}
		if err := r.signEntry(report.seat, kind, report.discriminator, payload, signed); err != nil {
			log.Printf("drop %s of seat %s: %v", kind, report.seat.seatID, err)
		}
		return
	}
	items := make([]runcontrol.BatchedReport, 0, len(reports))
	discriminators := make([]string, 0, len(reports))
	for _, report := range reports {
		items = append(items, report.item)
		discriminators = append(discriminators, report.seat.seatID+":"+report.discriminator)
	}
	err := r.signEntry(reports[0].seat, runcontrol.EntryReportsBatched, "batch:"+strings.Join(discriminators, ","),
		runcontrol.ReportsBatched{StepRef: step, SeatID: reports[0].seat.seatID, Items: items}, func() {
			signed()
			now := time.Now()
			for _, report := range reports[1:] {
				if current, ok := r.seats[runSeatKey(report.seat.runID, report.seat.seatID)]; ok && current.attemptID == report.seat.attemptID {
					current.lastEntryAt = now
				}
			}
		})
	if err == nil {
		return
	}
	half := len(reports) / 2
	r.signReports(batch, reports[:half])
	r.signReports(batch, reports[half:])
}

func (r *RunConnector) handleEvent(runID, seatID string, event runseat.Event) {
	r.mu.Lock()
	current, ok := r.seats[runSeatKey(runID, seatID)]
	if !ok {
		r.mu.Unlock()
		return
	}
	switch event.Kind {
	case runseat.EventTaskResult:
		if event.TaskResult != nil && current.running == event.TaskResult.InvocationID {
			current.running = ""
		}
	case runseat.EventLeft:
		current.left = true
	case runseat.EventFrame:
		if event.Frame != nil && frameType(event.Frame.Frame) == runcontrol.FrameFailed {
			current.left = true
		}
	}
	seat := *current
	seat.eventSeq, seat.eventAt = event.Seq, event.At
	r.mu.Unlock()
	discriminator := "ev" + strconv.FormatInt(event.Seq, 10)
	switch event.Kind {
	case runseat.EventReady:
		if event.Ready == nil {
			return
		}
		installed := event.Ready.Installed
		if installed == nil {
			installed = map[string]int64{}
		}
		r.appendEntry(seat, runcontrol.EntryMemberReady, "ready",
			runcontrol.MemberReady{SeatID: seatID, Protocol: event.Ready.Protocol, Installed: installed})
	case runseat.EventTaskResult:
		result := event.TaskResult
		if result == nil {
			return
		}

		discriminator = "inv" + result.InvocationID
		if result.Failure != nil {
			r.queueReport(seat, result.StepRef, discriminator, runcontrol.BatchedReport{Kind: runcontrol.EntryTaskFailed,
				InvocationID: result.InvocationID, SeatID: seatID, Failure: *result.Failure, WallSeconds: result.WallSeconds})
			return
		}
		outputs, metrics := result.Outputs, result.Metrics
		if outputs == nil {
			outputs = []runcontrol.PortArtifact{}
		}
		if metrics == nil {
			metrics = map[string]float64{}
		}
		r.queueReport(seat, result.StepRef, discriminator, runcontrol.BatchedReport{Kind: runcontrol.EntryTaskCompleted,
			InvocationID: result.InvocationID, SeatID: seatID, Outputs: outputs, Metrics: metrics, Units: result.Units,
			WallSeconds: result.WallSeconds})
	case runseat.EventLeft:
		if event.Left == nil {
			return
		}
		r.appendEntry(seat, runcontrol.EntryMemberLeft, "left", runcontrol.MemberLeft{SeatID: seatID, Reason: event.Left.Reason,
			Failure: event.Left.Failure})
	case runseat.EventFrame:
		if event.Frame != nil {
			r.frameEntry(seat, discriminator, *event.Frame)
		}
	case runseat.EventReceipts:
		r.takeReceipts(runID, event.Receipts)
	case runseat.EventRuntime:
		if event.Runtime != nil {
			r.announceRuntime(runID, seatID, seat.attemptID, *event.Runtime)
		}
	case runseat.EventStreamReceipts:
		r.takeStreamReceipts(seat, event.StreamReceipts)
	case runseat.EventCloneExported, runseat.EventCloneImported:
		r.cloneEntry(seat, event)
	case runseat.EventStreamExported:
		r.streamExportedEntry(seat, event)
	case runseat.EventContributionDropped:
		r.droppedEntry(seat, event.ContributionDropped)
	case runseat.EventModelsGrant:
		if event.ModelsGrant != nil {
			r.relayModelsGrant(runID, seatID, seat.attemptID, event.ModelsGrant.PublicKey)
		}
	}
}

func (r *RunConnector) droppedEntry(seat runSeat, dropped *runcontrol.ContributionDropped) {
	if dropped == nil {
		return
	}
	payload := *dropped

	payload.SeatID, payload.Cause, payload.Detail = seat.seatID, runcontrol.DropInputUnavailable, clip(payload.Detail, runcontrol.MaxDropDetail/2)
	item := ""
	if payload.Item != nil {
		item = "." + strconv.FormatInt(*payload.Item, 10)
	}
	r.appendEntry(seat, runcontrol.EntryContributionDropped, fmt.Sprintf("dropped:%s/%d/%s#%s:%d%s", payload.Phase, payload.Round, payload.StepID,
		payload.NodeID, payload.ContributionSequence, item), payload)
}

func frameType(frame json.RawMessage) string {
	var typed struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(frame, &typed)
	return typed.Type
}

func (r *RunConnector) frameEntry(seat runSeat, discriminator string, event runseat.FrameEvent) {
	metricsOrEmpty := func(metrics map[string]float64) map[string]float64 {
		if metrics == nil {
			return map[string]float64{}
		}
		return metrics
	}
	firstArtifact := func() (runcontrol.ArtifactDigest, bool) {
		if len(event.Artifacts) == 0 {
			return runcontrol.ArtifactDigest{}, false
		}
		return event.Artifacts[0].Artifact, true
	}
	switch frameType(event.Frame) {
	case runcontrol.FrameStepResult:
		var frame runcontrol.FrameStepResultMessage
		if json.Unmarshal(event.Frame, &frame) != nil {
			return
		}
		if event.Duty == "contribute" {
			report := runcontrol.BatchedReport{Kind: runcontrol.EntryContributionPublished, SeatID: seat.seatID,
				BaseVersion: frame.BaseVersion, Units: frame.Units, Metrics: metricsOrEmpty(frame.Metrics)}

			if report.Parts = contributionParts(event.Artifacts); report.Parts == nil {
				artifact, ok := firstArtifact()
				if !ok {
					log.Printf("seat %s: a contribution without its artifact", seat.seatID)
					return
				}
				report.Artifact = &artifact
			}
			grants := event.GrantIDs
			if grants == nil {
				grants = []string{}
			}

			report.GrantIDs = grants[:min(len(grants), runcontrol.MaxEntryItems)]
			r.queueReport(seat, frame.StepRef, discriminator, report)
			return
		}

		if event.Duty == "" {
			log.Printf("seat %s: a step.result for a step it was not opened", seat.seatID)
			return
		}
		outputs := make([]runcontrol.PortArtifact, 0, len(event.Artifacts))
		for _, output := range event.Artifacts {
			outputs = append(outputs, runcontrol.PortArtifact{Port: output.Port, Artifact: output.Artifact})
		}
		r.appendEntry(seat, runcontrol.EntryOutputsPublished, discriminator, runcontrol.OutputsPublished{StepRef: frame.StepRef,
			SeatID: seat.seatID, Slot: event.Slot, Duty: event.Duty, Part: event.Part, Outputs: outputs, Metrics: metricsOrEmpty(frame.Metrics),
			Units: frame.Units, BaseVersion: frame.BaseVersion})
	case runcontrol.FrameMergeResult:
		var frame runcontrol.FrameMergeResultMessage
		if json.Unmarshal(event.Frame, &frame) != nil {
			return
		}
		artifact, ok := firstArtifact()
		if !ok {
			log.Printf("seat %s: a merge result without its artifact", seat.seatID)
			return
		}
		nodeID := event.NodeID
		if nodeID == "" {
			nodeID = frame.NodeID
		}
		if nodeID != "" {

			r.appendEntry(seat, runcontrol.EntryMergeCompleted, discriminator, runcontrol.MergeCompleted{StepRef: frame.StepRef,
				SeatID: seat.seatID, NodeID: nodeID, Artifact: artifact, Metrics: metricsOrEmpty(frame.Metrics)})
			return
		}
		if event.Version == nil || event.ClosedSequence == 0 {
			log.Printf("seat %s: a merge result without its merge.request", seat.seatID)
			return
		}
		closed := event.ClosedSequence
		r.appendEntry(seat, runcontrol.EntryVersionPublished, discriminator, runcontrol.VersionPublished{StepRef: frame.StepRef,
			SeatID: seat.seatID, Object: frame.Object, Version: *event.Version, Artifact: artifact, ClosedSequence: &closed})
	case runcontrol.FrameVersionInstalled:
		var frame runcontrol.FrameVersionInstalledMessage
		if json.Unmarshal(event.Frame, &frame) == nil {
			r.appendEntry(seat, runcontrol.EntryVersionInstalled, discriminator,
				runcontrol.VersionInstalled{SeatID: seat.seatID, Object: frame.Object, Version: frame.Version})
		}
	case runcontrol.FrameMetrics:
		var frame runcontrol.FrameMetricsMessage
		if json.Unmarshal(event.Frame, &frame) == nil && len(frame.Metrics) > 0 {
			r.appendEntry(seat, runcontrol.EntryMetric, discriminator, runcontrol.Metric{SeatID: seat.seatID, Round: event.Round, Metrics: frame.Metrics})
		}
	case runcontrol.FrameScore:
		var frame runcontrol.FrameScoreMessage
		if json.Unmarshal(event.Frame, &frame) != nil {
			return
		}
		var method *string
		if frame.Method != "" {
			method = &frame.Method
		}
		r.appendEntry(seat, runcontrol.EntryScoreSubmitted, discriminator, runcontrol.ScoreSubmitted{SeatID: seat.seatID,
			Phase: frame.Phase, StepID: frame.StepID, Round: frame.Round, Method: method,
			Scores: []runcontrol.Score{{ContributionSequence: frame.ContributionSequence, Item: frame.Item, Value: frame.Value}}})
	case runcontrol.FrameFailed:
		var frame runcontrol.FrameFailedMessage
		if json.Unmarshal(event.Frame, &frame) != nil {
			return
		}
		detail := clip(frame.Message, 256)
		r.appendEntry(seat, runcontrol.EntryMemberLeft, "left", runcontrol.MemberLeft{SeatID: seat.seatID, Reason: "failed",
			Failure: &runcontrol.Failure{Code: frame.Code, Detail: &detail}})
	case runcontrol.FrameLog:
		var frame runcontrol.FrameLogMessage
		if json.Unmarshal(event.Frame, &frame) == nil {
			log.Printf("seat %s program %s: %s", seat.seatID, frame.Level, frame.Message)
		}
	}
}

func contributionParts(artifacts []runseat.OutputArtifact) []runcontrol.ShardArtifact {
	var parts []runcontrol.ShardArtifact
	for _, artifact := range artifacts {
		if artifact.Shard != nil {
			parts = append(parts, runcontrol.ShardArtifact{Shard: *artifact.Shard, Artifact: artifact.Artifact})
		}
	}
	slices.SortFunc(parts, func(left, right runcontrol.ShardArtifact) int { return cmp.Compare(left.Shard, right.Shard) })
	return parts
}
