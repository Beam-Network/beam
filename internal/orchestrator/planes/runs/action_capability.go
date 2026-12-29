package runs

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

func (a *ActionConnector) publishCapability(ctx context.Context) error {
	now := time.Now().UTC()
	if a.run != nil && a.run.isWithdrawn() {
		return a.publishWithdrawn(ctx, now)
	}

	classes := a.classesOn()
	capability := a.capabilityReportWith(now, classes)
	if _, err := actionrun.Encode(capability); err != nil && classes {

		if _, without := actionrun.Encode(a.capabilityReportWith(now, false)); without == nil {
			log.Printf("capability with reachability classes not encodable (%v): no classes on this session", err)
			a.setReachabilityOff()
			classes = false
			capability = a.capabilityReportWith(now, false)
		}
	}
	if _, err := actionrun.Encode(capability); err != nil && w3Capability(capability) {

		log.Printf("W3 capability not encodable (%v): the legacy capability on this session", err)
		a.setLegacy()
		capability = a.capabilityReportWith(now, classes)
	}
	value, err := a.request(ctx, "action_capability", capability)
	if err != nil {
		return err
	}
	ack := value.(*actionrun.ActionCapabilityAck)
	if ack.Accepted {
		if w3Capability(capability) {

			a.mu.Lock()
			a.legacyCapability = false
			if slices.Contains(capability.Features, actionrun.FeatureRunServeHead) {
				a.headsOff = false
			}
			a.mu.Unlock()
		}
		a.sharedAccepted.Store(slices.Contains(capability.Features, actionrun.FeatureRunSeatShared))
		if slices.Contains(capability.Features, actionrun.FeatureRunSeatSpread) {
			a.mu.Lock()
			a.spreadOff = false
			a.mu.Unlock()
		}
		if slices.Contains(capability.Features, actionrun.FeatureRunSeatReserved) {
			a.mu.Lock()
			a.reservedOff = false
			a.mu.Unlock()
		}
		if slices.Contains(capability.Features, actionrun.FeatureRunServeGrant) {
			a.mu.Lock()
			a.grantOff = false
			a.mu.Unlock()
		}
		if slices.Contains(capability.Features, actionrun.FeatureRunModelsGrant) {
			a.mu.Lock()
			a.modelsGrantOff = false
			a.mu.Unlock()
		}
		switch {
		case carriesReachability(capability):
			a.relaysAccepted.Store(slices.Contains(capability.Features, actionrun.FeatureRunCircuitRelay))
			if slices.Contains(capability.Features, actionrun.FeatureRunCircuitCross) {

				a.crossAccepted.Store(true)
			}
			a.mu.Lock()
			a.reachabilityOff = false
			if slices.Contains(capability.Features, actionrun.FeatureRunCircuitCross) {
				a.crossOff = false
			}
			if slices.Contains(capability.Features, actionrun.FeatureRunCircuitReverse) {
				a.reverseOff = false
			}
			if slices.Contains(capability.Features, actionrun.FeatureRunCircuitRelay) {
				a.relayOff = false
			}
			a.mu.Unlock()
			a.reachabilityAccepted.Store(true)
		case !classes:
			a.reachabilityAccepted.Store(false)
			a.relaysAccepted.Store(false)
		}

		a.logAccepted(capability)
		return nil
	}
	code := "unknown"
	if ack.Error != nil {
		code = ack.Error.Code
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunSeatReserved) {

		a.mu.Lock()
		a.reservedOff, a.reservedOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.seat.reserved as unreadable (an Action Runtime that predates it): reserved Workers stay unlisted on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunModelsGrant) {

		a.mu.Lock()
		a.modelsGrantOff, a.modelsGrantOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.models.grant as unreadable (an AR older than item 195): no seats reading gated Beam Hub models on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunServeGrant) {

		a.mu.Lock()
		a.grantOff, a.grantOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.serve.grant as unreadable (an AR older than item 193): no serve seats of private Beam Hub models on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunSeatSpread) {

		a.mu.Lock()
		a.spreadOff, a.spreadOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.seat.spread as unreadable (an AR older than item 169): no spread keys on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunCircuitCross) {

		a.mu.Lock()
		a.crossOff, a.crossOffAt = true, time.Now()
		a.mu.Unlock()

		a.crossAccepted.Store(false)
		log.Printf("AR refused the capability carrying run.circuit.cross as unreadable (an AR older than item 167 (k)): Worker links across orchestrators stay direct on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunCircuitRelay) {

		a.mu.Lock()
		a.relayOff, a.relayOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.circuit.relay as unreadable (an AR older than item 167 (i)): no Worker pair relays on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunCircuitReverse) {

		a.mu.Lock()
		a.reverseOff, a.reverseOffAt = true, time.Now()
		a.mu.Unlock()
		log.Printf("AR refused the capability carrying run.circuit.reverse as unreadable (an AR older than item 167 (h)): no reverse dial feature on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && carriesReachability(capability) {

		a.setReachabilityOff()
		log.Printf("AR refused the capability carrying reachability classes as unreadable (an AR older than item 167): no classes on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && slices.Contains(capability.Features, actionrun.FeatureRunServeHead) {

		a.setHeadsOff()
		log.Printf("AR refused the capability carrying run.serve.head as unreadable (an AR older than HW1): no Worker heads on this session")
		return a.publishCapability(ctx)
	}
	if code == "invalid_payload" && w3Capability(capability) && a.policy.CapacityReport != CapacityReportSummary {

		a.setLegacy()
		log.Printf("AR refused the capability as unreadable (an AR older than W3): the legacy capability on this session")
		return a.publishCapability(ctx)
	}
	return fmt.Errorf("action capability refused: %s", code)
}

func (a *ActionConnector) withdrawnCapability(now time.Time, links bool) actionrun.ActionCapability {
	features := []string{actionrun.WorkerFeatureRunSeat}
	if links {
		kept := []string{}
		for _, feature := range a.capabilityWith(now, a.classesOn()).Features {
			switch feature {
			case "action.exchange", actionrun.FeatureRunCircuitReverse, actionrun.FeatureRunCircuitRelay, actionrun.FeatureRunCircuitCross:
				kept = append(kept, feature)
			}
		}
		if slices.ContainsFunc(kept, func(feature string) bool { return strings.HasPrefix(feature, "run.circuit.") }) {
			kept = append(kept, actionrun.WorkerFeatureRunStreams)
		}
		features = append(features, kept...)
	}
	return actionrun.ActionCapability{Header: header("action_capability", ""), Sequence: now.UnixMilli(),
		ReportedAt: timestamp(now), Runtimes: a.policy.Runtimes, Features: features,
		AcceptedTrustLevels: a.policy.TrustLevels, MaxConcurrentActions: a.maxConcurrent(), Workers: []actionrun.WorkerCapability{}}
}

func (a *ActionConnector) publishWithdrawn(ctx context.Context, now time.Time) error {
	capability := a.withdrawnCapability(now, true)
	for {
		value, err := a.request(ctx, "action_capability", capability)
		if err != nil {
			return err
		}
		ack := value.(*actionrun.ActionCapabilityAck)
		if ack.Accepted {
			a.logAccepted(capability)
			return nil
		}
		code := "unknown"
		if ack.Error != nil {
			code = ack.Error.Code
		}
		if code != "invalid_payload" || len(capability.Features) == 1 {
			return fmt.Errorf("withdrawn action capability refused: %s", code)
		}
		log.Printf("AR refused the withdrawn action capability as unreadable: run.seat alone on this report")
		capability = a.withdrawnCapability(now, false)
		capability.Sequence++
	}
}

func (a *ActionConnector) logAccepted(capability actionrun.ActionCapability) {
	line := acceptedCapability(capability)
	a.mu.Lock()
	changed := line != a.acceptedLogged
	a.acceptedLogged = line
	a.mu.Unlock()
	if changed {
		log.Print(line)
	}
}

func acceptedCapability(capability actionrun.ActionCapability) string {
	features := strings.Join(capability.Features, ",")
	summary := capability.Capacity
	if summary == nil {
		return fmt.Sprintf("AR accepted the action capability: features %s; no capacity summary, %d Workers listed",
			features, len(capability.Workers))
	}
	totals, ceiling := summary.Totals, summary.Ceiling
	total := func(name string, value actionrun.CapacityTotal) string {
		return fmt.Sprintf("%s %d/%d/%d", name, value.Declared, value.Budget, value.Free)
	}
	health := ""
	if summary.Health != nil {
		health = fmt.Sprintf("; health min=%.2f mean=%.2f", summary.Health.Min, summary.Health.Mean)
	}
	return fmt.Sprintf("AR accepted the action capability: features %s; capacity summary: %d Workers (Worker features %s), %d idle; "+
		"ceiling memory=%v vram=%v scratch=%v cpu=%v; declared/budget/free %s, %s, %s, %s, %s%s",
		features, summary.Workers.Available, strings.Join(summary.Features, ","), summary.Workers.Idle,
		ceiling.Memory, ceiling.VRAM, ceiling.Scratch, ceiling.CPU, total("cpu_millis", totals.CPUMillis), total("memory_bytes", totals.MemoryBytes),
		total("scratch_bytes", totals.ScratchBytes), total("vram_bytes", totals.VRAMBytes), total("gpus", totals.GPUs), health)
}

func w3Capability(capability actionrun.ActionCapability) bool {
	return capability.Capacity != nil || slices.Contains(capability.Features, actionrun.FeatureRunSeatShared) ||
		slices.Contains(capability.Features, actionrun.FeatureRunServeHead)
}

func carriesReachability(capability actionrun.ActionCapability) bool {
	return (capability.Capacity != nil && capability.Capacity.Reachability != nil) ||
		slices.ContainsFunc(capability.Workers, func(worker actionrun.WorkerCapability) bool { return worker.Reachability != "" })
}

func (a *ActionConnector) setReachabilityOff() {
	a.mu.Lock()
	a.reachabilityOff, a.reachabilityOffAt = true, time.Now()
	a.mu.Unlock()
	a.reachabilityAccepted.Store(false)
}

func (a *ActionConnector) classesOn() bool {
	if a.run == nil || a.run.reachability == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.reachabilityOff || time.Since(a.reachabilityOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesRelays() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.relayOff || time.Since(a.relayOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesCross() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.crossOff || time.Since(a.crossOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesGrants() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.grantOff || time.Since(a.grantOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesReserved() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.reservedOff || time.Since(a.reservedOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesModelsGrants() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.modelsGrantOff || time.Since(a.modelsGrantOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesSpread() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.spreadOff || time.Since(a.spreadOffAt) >= legacyRetry
}

func (a *ActionConnector) advertisesReverse() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.reverseOff || time.Since(a.reverseOffAt) >= legacyRetry
}

func (a *ActionConnector) setHeadsOff() {
	a.mu.Lock()
	a.headsOff, a.headsOffAt = true, time.Now()
	a.mu.Unlock()
}

func (a *ActionConnector) advertisesHeads() bool {
	if !a.policy.Serve || a.policy.NoServeHeads {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.headsOff || time.Since(a.headsOffAt) >= legacyRetry
}

func (a *ActionConnector) setLegacy() {
	a.mu.Lock()
	a.legacyCapability, a.legacyAt = true, time.Now()
	a.mu.Unlock()
	a.sharedAccepted.Store(false)
}

func (a *ActionConnector) legacy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.legacyCapability && time.Since(a.legacyAt) < legacyRetry
}

func (a *ActionConnector) reportsSummary() bool {
	switch a.policy.CapacityReport {
	case CapacityReportWorkers:
		return false
	case CapacityReportSummary:
		return true
	}
	return !a.legacy()
}
