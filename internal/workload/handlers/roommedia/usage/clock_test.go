package usage

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestStalledTick(t *testing.T) {
	for _, silent := range []bool{false, true} {
		b := newBench(t, mc.RoleSFU, benchStart)
		connection := participant(b.reporter, "nonce-stalled-00001", TransportWHEP)
		connection.Connect()
		each := func(int) {
			if !silent {
				connection.AddRTP(0, 1000, 0)
			}
		}
		b.run(30, each)
		b.now = b.now.Add(14 * time.Second)
		each(0)
		b.run(30, each)
		b.reporter.Flush()
		if sum, _ := b.usage(connection.ID()); sum.ConnectedMS != 74_000 {
			t.Fatalf("silent %v: %d", silent, sum.ConnectedMS)
		}
	}
}

func TestClockStepsForward(t *testing.T) {
	for _, step := range []time.Duration{time.Millisecond, 400 * time.Millisecond, 999 * time.Millisecond, time.Second, 3 * time.Second, 7 * time.Minute} {
		b := newBench(t, mc.RoleEdge, benchStart)
		link := mc.NodeIdentityPrefix + "shield-1"
		stream := func() *Connection {
			return b.reporter.Open(ConnectionInfo{Identity: &link, Direction: DirectionEgress, Transport: TransportChild, Detached: true})
		}
		nonce, identity := "nonce-forward-00001", "user-1"
		player := func() *Connection {
			return b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
				RequestTargetMS: 6_000, Versions: OnlyV2})
		}
		through, ended, lost := stream(), stream(), stream()
		held, idle := player(), player()
		for _, connection := range []*Connection{through, ended, lost} {
			connection.Connect()
		}
		held.Begin(b.reporter.NowMS())
		request := func(connection *Connection) {
			connection.Begin(b.reporter.NowMS())
			connection.Finish(b.reporter.NowMS(), 100, mc.ClassHD, true)
		}
		b.run(30, func(second int) {
			if second%4 == 0 {
				request(idle)
			}
		})

		b.now = b.now.Add(500 * time.Millisecond)
		b.now, b.stepped = b.now.Add(step), b.stepped+step
		ended.Close()
		lost.Disconnect()
		b.now = b.now.Add(500 * time.Millisecond)
		b.reporter.tick()
		b.run(29, func(second int) {
			if second%4 == 0 {
				request(idle)
			}
		})
		for _, connection := range []*Connection{through, held, idle} {
			connection.CloseExpired()
		}
		b.now = b.now.Add(time.Millisecond)
		b.reporter.Flush()

		for name, check := range map[string]struct {
			connection *Connection
			want       int64
		}{"through": {through, 60_000}, "ended": {ended, 30_500}, "lost": {lost, 30_500}, "held": {held, 60_000}, "idle": {idle, 60_000}} {
			sum, intervals := b.usage(check.connection.ID())

			if diff := sum.ConnectedMS - check.want; diff > 10 || diff < -1010 {
				t.Fatalf("%s across a step of %s: %d ms of %d, %v", name, step, sum.ConnectedMS, check.want, intervals)
			}
			if mediaOver := sum.MediaMS > sum.ConnectedMS; mediaOver {
				t.Fatalf("%s: media %d of %d", name, sum.MediaMS, sum.ConnectedMS)
			}
		}
	}

	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-slewed-000001", TransportWHEP)
	connection.Connect()
	b.run(180, func(int) {
		connection.AddRTP(0, 1000, 0)
		b.now, b.stepped = b.now.Add(300*time.Millisecond+400*time.Microsecond), b.stepped+300*time.Millisecond+400*time.Microsecond
	})
	b.reporter.Flush()
	sum, intervals := b.usage(connection.ID())
	if diff := sum.ConnectedMS - 180_000; max(diff, -diff) > 5 || mc.UnionMS(intervals) < 230_000 || sum.MediaMS > sum.ConnectedMS {
		t.Fatalf("%+v %v", sum, intervals)
	}
	for _, report := range b.v2s {
		if report.Connections[0].Intervals != nil {
			t.Fatal("a hole for a small step")
		}
	}
}

func TestDisconnectTwice(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-twice-0000001", TransportWHEP)
	connection.Connect()
	b.run(10, nil)
	connection.Disconnect()
	connection.AddRTP(0, 1000, 0)
	connection.Disconnect()
	b.run(1, nil)
	if total, _ := connection.Totals(b.reporter.NowMS()); total != 11_000 {
		t.Fatal(total)
	}
}

func TestPauseWithHeldRequests(t *testing.T) {
	b := newBench(t, mc.RoleEdge, benchStart)
	nonce, identity := "nonce-held-00000001", "user-1"
	connection := b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
		RequestTargetMS: 6_000, Versions: OnlyV2})
	b.run(5, nil)
	connection.Begin(b.reporter.NowMS())
	b.run(10, nil)
	b.now, b.stepped = b.now.Add(time.Hour), b.stepped+time.Hour
	b.run(3, nil)
	connection.Finish(b.reporter.NowMS(), 1000, mc.ClassHD, true)
	b.run(20, nil)
	b.reporter.Flush()

	if sum, intervals := b.usage(connection.ID()); sum.ConnectedMS != 19_000 {
		t.Fatal(sum.ConnectedMS, intervals)
	}
}

func TestClockStepsBack(t *testing.T) {
	for _, v2 := range []bool{true, false} {
		b := newBench(t, mc.RoleSFU, benchStart.Add(30*time.Minute))
		b.v2 = v2
		connection := participant(b.reporter, "nonce-step-00000001", TransportWHEP)
		connection.Connect()
		b.run(90, func(int) { connection.AddRTP(1000, 1000, 0) })
		before, _ := connection.Totals(b.reporter.NowMS())
		back := b.now.Add(-20 * time.Minute)
		b.stepped -= b.now.Sub(back)
		b.now = back
		b.run(300, func(int) { connection.AddRTP(1000, 1000, 0) })
		if after, _ := connection.Totals(b.reporter.NowMS()); after-before < 299_000 || after-before > 301_000 {
			t.Fatalf("v2 %v: totals from %d to %d", v2, before, after)
		}
		var bytes, starts int64
		reports := 0
		for _, report := range b.v1s {
			reports++
			bytes += report.Totals.EgressBytes
			if report.PeriodStartMS == back.Add(time.Second).UnixMilli() {
				starts++
			}
		}
		for _, report := range b.v2s {
			reports++
			bytes += report.Totals.EgressMediaBytes
			if report.PeriodStartMS == back.Add(time.Second).UnixMilli() {
				starts++
			}
		}

		if reports != 6 || starts != 1 || v2 && bytes != 360_000 || b.reporter.Refused() != 0 {
			t.Fatalf("v2 %v: %d reports, %d at the new time, %d bytes, %d refused", v2, reports, starts, bytes, b.reporter.Refused())
		}
	}
}

func TestPhaseAfterAnHourCut(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(58*time.Minute+37*time.Second))
	b.run(400, nil)
	for index, report := range b.v2s {
		end := time.UnixMilli(report.PeriodEndMS).UTC()
		if end.Second() != 37 && report.PeriodEndMS%hourMS != 0 {
			t.Fatalf("report %d ends at %s", index, end)
		}
	}
	if len(b.v2s) != 7 {
		t.Fatal(len(b.v2s))
	}

	b = newBench(t, mc.RoleSFU, benchStart.Add(58*time.Minute))
	b.run(119, nil)
	b.now = b.now.Add(1003 * time.Millisecond)
	b.reporter.tick()
	if len(b.v2s) != 2 || b.v2s[1].PeriodEndMS%hourMS != 0 {
		t.Fatalf("%d reports", len(b.v2s))
	}
}

func TestHourCutsAreBounded(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-jump-00000001", TransportWHEP)
	connection.Connect()
	b.run(10, nil)
	b.now, b.stepped = b.now.Add(100_000*time.Hour), b.stepped+100_000*time.Hour
	b.run(5, nil)
	for _, report := range b.v2s[1:] {
		if report.PeriodStartMS%hourMS != 0 {
			t.Fatalf("a cut off the hour: %+v", report)
		}
	}
	if len(b.v1s)+len(b.v2s) > maxHourCuts+2 {
		t.Fatalf("%d reports", len(b.v1s)+len(b.v2s))
	}
}

func TestSentWithoutICEIsTheReference(t *testing.T) {
	for seed := int64(0); seed < 1_000; seed++ {
		random := rand.New(rand.NewSource(seed))
		b := newBench(t, mc.RoleSFU, benchStart)
		connection := participant(b.reporter, fmt.Sprintf("nonce-ice-%08d", seed), TransportWHEP)
		start := benchStart.UnixMilli()
		var ice, sent []mc.UsageInterval
		connection.Connect()
		up, connected, lostAt := int64(0), true, int64(0)
		for second := int64(0); second < 50; second++ {
			flip := random.Intn(6) == 0
			if flip {
				at := second*1000 + int64(random.Intn(400))
				b.now = benchStart.Add(time.Duration(at) * time.Millisecond)
				if connected {
					connection.Disconnect()
					ice, lostAt = append(ice, mc.UsageInterval{start + up, start + at}), at
				} else {
					connection.Connect()
					up = at
				}
				connected = !connected
			}
			if random.Intn(3) > 0 {
				b.now = benchStart.Add(time.Duration(second*1000+700) * time.Millisecond)
				connection.AddRTP(0, 500, 0)
				if !connected {
					sent = append(sent, mc.UsageInterval{start + max(second*1000, lostAt), start + (second+1)*1000})
				}
			}
			b.now = benchStart.Add(time.Duration(second+1) * time.Second)
			b.reporter.tick()
		}
		if connected {
			ice = append(ice, mc.UsageInterval{start + up, start + 50_000})
		}
		connection.mu.Lock()
		got := connection.presence.cut(start + 50_000)
		connection.mu.Unlock()
		if want := mc.RTCConnectedIntervals(ice, sent); !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d\nice  %v\nsent %v\n got %v\nwant %v", seed, ice, sent, got, want)
		}
	}
}

func TestPublisherHoles(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	publisher := participant(b.reporter, "nonce-holes-0000001", TransportWHIP)
	publisher.Connect()
	b.run(30, func(second int) {
		publisher.AddRTP(0, 1000, 0)
		if second == 10 {
			publisher.Disconnect()
		}
		if second == 20 {
			publisher.Connect()
		}
	})
	publisher.Close()
	if total, _ := publisher.Totals(b.reporter.NowMS()); total != 20_000 {
		t.Fatal(total)
	}
}

func TestQueueOfPeriodsIsBounded(t *testing.T) {
	queue, blocked := newJobQueue(), make(chan struct{})
	started := make(chan struct{})
	queue.add(func() { close(started); <-blocked })
	<-started
	for range jobsMax {
		if !queue.add(func() {}) {
			t.Fatal("refused below the bound")
		}
	}
	if queue.add(func() {}) {
		t.Fatal("not bounded")
	}
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-queued-000001", TransportWHEP)
	connection.proof = GrantProof("brg1.x", 1)
	connection.Connect()
	b.run(10, nil)
	b.reporter.jobs = queue
	b.reporter.report(b.reporter.NowMS())
	if connection.Proof() == nil {
		t.Fatal("a lost period kept the proof")
	}
	close(blocked)
	queue.close()
}

type slowStore struct {
	memoryStore
	release chan struct{}
}

func (s *slowStore) Save(sequence int64) error {
	<-s.release
	return s.memoryStore.Save(sequence)
}

func TestSlowDisk(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(nil)
	store := &slowStore{release: make(chan struct{})}
	var mu sync.Mutex
	var sequences []int64
	reporter, err := New(Config{WorkloadID: "wl-1", SessionID: "msn_bench", NodeID: "sfu-1", WorkerID: "worker-1", Role: mc.RoleSFU, Period: time.Second,
		Features: func() (bool, bool) { return true, false }, Sequences: store, Sink: func(message mc.UsageReportMessage) error {
			report, err := mc.DecodeUsageReportV2(message.Report, key.Public().(ed25519.PublicKey))
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			sequences = append(sequences, report.Sequence)
			mu.Unlock()
			return nil
		}}, key)
	if err != nil {
		t.Fatal(err)
	}
	connection := participant(reporter, "nonce-disk-00000001", TransportWHEP)
	connection.Connect()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		reporter.Run(ctx)
		close(done)
	}()
	deadline := time.After(6 * time.Second)
	for ticks := 0; ticks < 3; {
		select {
		case <-deadline:
			t.Fatal("the samples wait for the disk")
		case <-time.After(50 * time.Millisecond):
			connection.AddRTP(0, 100, 0)
			connection.mu.Lock()
			if connection.mediaSeen > 0 && connection.sampledMS > 0 {
				ticks = int((connection.sampledMS - connection.presence.(*transport).first) / 1000)
			}
			connection.mu.Unlock()
		}
	}
	cancel()
	close(store.release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(sequences) < 3 {
		t.Fatal(sequences)
	}
	for index, sequence := range sequences {
		if sequence != int64(index+1) {
			t.Fatal(sequences)
		}
	}
}
