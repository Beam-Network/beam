package gcc

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/pion/logging"
)

const (
	audioPacket = 140
	videoPacket = 1200
	pathDelay   = 30 * time.Millisecond
)

type replayPacket struct {
	sent    time.Duration
	arrived time.Duration
	size    int
}

type replayUpdate struct {
	at    time.Duration
	stats DelayStats
}

const speakerJitter = 10 * time.Millisecond

func twoSpeakers(seed uint64, from, to time.Duration) []replayPacket {
	random := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // a reproducible jitter, not a secret
	late := func() time.Duration { return time.Duration(random.Int64N(int64(speakerJitter))) }
	var packets []replayPacket
	for sent := from; sent < to; sent += 20 * time.Millisecond {
		packets = append(packets,
			replayPacket{sent: sent + late(), size: audioPacket},
			replayPacket{sent: sent + 4*time.Millisecond + late(), size: audioPacket})
	}
	slices.SortFunc(packets, func(a, b replayPacket) int { return cmp.Compare(a.sent, b.sent) })

	return packets
}

func video(from, to time.Duration) []replayPacket {
	var packets []replayPacket
	for frame := from; frame < to; frame += time.Second / 30 {
		for i := range 7 {
			packets = append(packets, replayPacket{sent: frame + time.Duration(i)*500*time.Microsecond, size: videoPacket})
		}
	}

	return packets
}

func arrive(packets []replayPacket, jitter time.Duration, queue func(time.Duration) time.Duration) []replayPacket {
	random := rand.New(rand.NewPCG(528, 145)) //nolint:gosec // a reproducible jitter, not a secret
	for i := range packets {
		packets[i].arrived = packets[i].sent + pathDelay + queue(packets[i].sent)
		if jitter > 0 {
			packets[i].arrived += time.Duration(random.Int64N(int64(jitter)))
		}
	}

	return packets
}

func noQueue(time.Duration) time.Duration { return 0 }

func replay(t *testing.T, initial int, packets []replayPacket) []replayUpdate {
	t.Helper()
	slices.SortFunc(packets, func(a, b replayPacket) int { return cmp.Compare(a.sent, b.sent) })
	start := time.Unix(1_000_000, 0)
	clock := start
	var updates []replayUpdate
	controller := newDelayController(delayControllerConfig{
		nowFn:          func() time.Time { return clock },
		initialBitrate: initial,
		minBitrate:     100_000,
		maxBitrate:     30_000_000,
	}, logging.NewDefaultLoggerFactory())
	controller.onUpdate(func(stats DelayStats) {
		updates = append(updates, replayUpdate{at: clock.Sub(start), stats: stats})
	})
	next := 0
	for feedback := 100 * time.Millisecond; next < len(packets); feedback += 100 * time.Millisecond {
		var acks []acknowledgment
		for ; next < len(packets) && packets[next].arrived <= feedback; next++ {
			acks = append(acks, acknowledgment{
				SequenceNumber: uint16(next), //nolint:gosec // wraps as a transport-wide sequence number does
				Size:           packets[next].size,
				Departure:      start.Add(packets[next].sent),
				Arrival:        start.Add(packets[next].arrived),
			})
		}
		clock = start.Add(feedback)
		controller.updateDelayEstimate(acks)
		controller.updateDelayEstimate(nil)
	}
	if err := controller.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	return updates
}

func TestInterleavedAudioOnACleanPathMeasuresNoDelay(t *testing.T) {
	packets := arrive(twoSpeakers(1, 0, 2*time.Second), 0, noQueue)
	var groups []arrivalGroup
	var measurements []time.Duration
	estimator := newSlopeEstimator(estimatorFunc(identity), func(stats DelayStats) {
		measurements = append(measurements, stats.Measurement)
	})
	acks := make([]acknowledgment, len(packets))
	for i, p := range packets {
		acks[i] = acknowledgment{
			SequenceNumber: uint16(i), //nolint:gosec // fewer than 65536 packets
			Size:           p.size,
			Departure:      time.Time{}.Add(p.sent),
			Arrival:        time.Time{}.Add(p.arrived),
		}
	}
	feedback := make(chan []acknowledgment, 1)
	feedback <- acks
	close(feedback)
	newArrivalGroupAccumulator().run(feedback, func(group arrivalGroup) {
		groups = append(groups, group)
		estimator.onArrivalGroup(group)
	})

	pairs := 0
	for _, group := range groups {
		if group.sent != group.departure {
			pairs++
		}
	}
	if pairs == 0 || pairs == len(groups) {
		t.Fatalf("%d of %d groups hold two packets, want both kinds", pairs, len(groups))
	}
	for i, measurement := range measurements {
		if measurement != 0 {
			t.Fatalf("measurement %d = %v on a path of constant delay, want 0", i, measurement)
		}
	}
}

func TestAnIncreaseNeverLowersTheTarget(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	var updates []DelayStats
	controller := newRateController(func() time.Time { return clock }, 2_000_000, 100_000, 30_000_000,
		func(stats DelayStats) { updates = append(updates, stats) })
	step := func(received int, use usage) {
		clock = clock.Add(100 * time.Millisecond)
		controller.onReceivedRate(received)
		controller.onDelayStats(DelayStats{Usage: use})
	}
	step(2_000_000, usageNormal)
	step(2_000_000, usageOver)
	step(2_000_000, usageNormal)
	step(1_000_000, usageOver)

	step(500_000, usageNormal)
	for range 20 {
		step(400_000, usageNormal)
	}

	decrease := -1
	for i, update := range updates {
		if update.State == stateDecrease {
			decrease = i
		}
	}
	if decrease < 0 || updates[decrease].TargetBitrate != 850_000 || decrease == len(updates)-1 {
		t.Fatalf("updates %+v, want a decrease to 850000 then increases", updates)
	}
	for i := decrease + 1; i < len(updates); i++ {
		if updates[i].TargetBitrate < updates[i-1].TargetBitrate {
			t.Fatalf("increase %d lowered the target from %d to %d",
				i, updates[i-1].TargetBitrate, updates[i].TargetBitrate)
		}
	}
}

func TestAudioOnlyJitterKeepsTheEstimate(t *testing.T) {
	const initial = 2_500_000
	for seed := uint64(1); seed <= 4; seed++ {
		updates := replay(t, initial, arrive(twoSpeakers(seed, 0, 30*time.Second), time.Millisecond, noQueue))

		if len(updates) == 0 {
			t.Fatalf("seed %d: no update", seed)
		}
		for _, update := range updates {
			if update.stats.State == stateDecrease {
				t.Fatalf("seed %d: decrease to %d at %v on a clean path", seed, update.stats.TargetBitrate, update.at)
			}
		}
		if final := updates[len(updates)-1].stats.TargetBitrate; final < initial {
			t.Fatalf("seed %d: target %d after 30 s of audio, want at least %d", seed, final, initial)
		}
	}
}

func TestAGrowingQueueIsStillDetected(t *testing.T) {
	const queueFrom = 5 * time.Second
	for _, growth := range []time.Duration{50 * time.Millisecond, 20 * time.Millisecond} {
		t.Run(growth.String()+"/s", func(t *testing.T) {
			packets := append(video(0, 8*time.Second), twoSpeakers(1, 0, 8*time.Second)...)
			updates := replay(t, 2_500_000, arrive(packets, time.Millisecond, func(sent time.Duration) time.Duration {
				if sent < queueFrom {
					return 0
				}

				return time.Duration(growth.Seconds() * float64(sent-queueFrom))
			}))

			for _, update := range updates {
				if update.stats.State != stateDecrease {
					continue
				}
				if update.at < queueFrom {
					t.Fatalf("decrease at %v, before the queue", update.at)
				}
				detected := update.at - queueFrom
				if detected > 1500*time.Millisecond {
					t.Fatalf("queue detected after %v, want within 1.5 s", detected)
				}
				t.Logf("queue detected after %v", detected)

				return
			}
			t.Fatal("queue not detected")
		})
	}
}
