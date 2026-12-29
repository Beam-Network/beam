package runs

import (
	"context"
	"log"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

var seatRuntimeRetry = 5 * time.Second

func (r *RunConnector) announceRuntime(runID, seatID, attemptID string, runtime runcontrol.SeatEndpoint) {
	r.mu.Lock()
	seat, ok := r.seats[runSeatKey(runID, seatID)]
	kind := ""
	switch {
	case ok && seat.serve != nil && runtime.Protocol == runcontrol.ServeSessionsProtocol:
		kind = "serve"
	case ok && seat.offerStreams != nil && runtime.Protocol == runcontrol.RunStreamsProtocol:
		kind = "lane"
	}
	if kind == "" || seat.attemptID != attemptID {
		r.mu.Unlock()
		log.Printf("ignore %s runtime of %s/%s: not a seat of this orchestrator serving it", runtime.Protocol, runID, seatID)
		return
	}
	latest, protocol := runtime, runtime.Protocol
	if seat.endpoints == nil {
		seat.endpoints, seat.runtimeAcked = map[string]*runcontrol.SeatEndpoint{}, map[string]bool{}
	}
	seat.endpoints[protocol], seat.runtimeAcked[protocol] = &latest, false
	r.mu.Unlock()
	r.goSafe("seat_runtime", func() {
		for {
			r.mu.Lock()
			current, ok := r.seats[runSeatKey(runID, seatID)]
			live := ok && current.attemptID == attemptID && current.stopReason == "" && current.endpoints[protocol] == &latest
			r.mu.Unlock()
			if !live {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), actionAckDeadline+5*time.Second)
			value, err := r.request(ctx, "seat_runtime", runcontrol.SeatRuntime{Header: runHeader("seat_runtime"),
				RunID: runID, SeatID: seatID, AttemptID: attemptID, Runtime: latest})
			cancel()
			if err == nil {
				ack := value.(*runcontrol.SeatRuntimeAck)
				if ack.Accepted {
					r.mu.Lock()
					if current, ok := r.seats[runSeatKey(runID, seatID)]; ok && current.endpoints[protocol] == &latest {
						current.runtimeAcked[protocol] = true
					}
					r.mu.Unlock()
					log.Printf("%s runtime of %s/%s announced: %s (expires %s)", kind, runID, seatID, latest.BaseURL, latest.ExpiresAt)
					return
				}

				log.Printf("%s runtime of %s/%s refused: %s", kind, runID, seatID, ack.Error.Code)
				return
			} else {
				log.Printf("send %s runtime of %s/%s: %v", kind, runID, seatID, err)
			}
			time.Sleep(seatRuntimeRetry)
		}
	})
}
