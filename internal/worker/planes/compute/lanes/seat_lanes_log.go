package lanes

import (
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

type laneNote struct {
	kind   runstream.EventKind
	stream [16]byte
}

func (r *workerRun) note(key, format string, args ...any) {
	r.mu.Lock()
	seen := r.notes[key]
	r.notes[key] = true
	r.mu.Unlock()
	if !seen {
		log.Printf("run %s lanes: "+format, append([]any{r.run}, args...)...)
	}
}

func (r *workerRun) logApplied(seatID string, epoch uint64, grants []runcontrol.PairGrant, circuitID string) {
	inHost, circuit, other := 0, 0, map[string]int{}
	r.keysMu.RLock()
	for _, grant := range grants {
		peer := grant.ToSeat
		if peer == seatID {
			peer = grant.FromSeat
		}
		switch {
		case r.local[peer]:
			inHost++
		case grant.Carrier == runstream.CarrierCircuit:
			circuit++
		default:
			other[grant.Carrier]++
		}
	}
	r.keysMu.RUnlock()
	counts := []string{fmt.Sprintf("%d with this Worker's seats (in-host)", inHost), fmt.Sprintf("%d with other Workers' seats (circuit)", circuit)}
	carriers := make([]string, 0, len(other))
	for carrier := range other {
		carriers = append(carriers, carrier)
	}
	sort.Strings(carriers)
	for _, carrier := range carriers {
		counts = append(counts, fmt.Sprintf("%d over %s", other[carrier], carrier))
	}
	named := circuitID
	if named == "" {
		named = "none"
	}
	log.Printf("run %s lanes: seat %s applied the directory of epoch %d: %d pair grants, %s; run circuit %s",
		r.run, seatID, epoch, len(grants), strings.Join(counts, ", "), named)
	if circuit > 0 && circuitID == "" {
		log.Printf("run %s lanes: seat %s: its %d pairs with other Workers' seats wait: its orchestrator named no run circuit (the run's exchange session is not open there)",
			r.run, seatID, circuit)
	}
}

func (r *workerRun) logStream(event runstream.Event) {
	pair := event.Lane + " " + event.FromSeat + "→" + event.ToSeat
	switch event.Kind {
	case runstream.EventCredit:
		log.Printf("run %s lanes: %s: stream open, the receiving host gave credit", r.run, pair)
	case runstream.EventDelivery:
		log.Printf("run %s lanes: %s: first frame received from the sending host", r.run, pair)
	case runstream.EventReceipt:
		if event.Receipt != nil {
			log.Printf("run %s lanes: %s: first receipt, frames %d..%d (%d frames, %d bytes)",
				r.run, pair, event.Receipt.Seq[0], event.Receipt.Seq[1], event.Receipt.Frames, event.Receipt.Bytes)
		}
	case runstream.EventLost:
		log.Printf("run %s lanes: %s: frames %d..%d lost (%s)", r.run, pair, event.Seq[0], event.Seq[1], event.Reason)
	case runstream.EventClosed:
		log.Printf("run %s lanes: %s: stream closed (%s)", r.run, pair, event.Reason)
	}
}
