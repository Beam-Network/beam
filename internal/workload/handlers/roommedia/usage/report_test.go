package usage

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type bench struct {
	t        *testing.T
	now      time.Time
	key      ed25519.PrivateKey
	v2       bool
	fail     bool
	role     string
	store    *memoryStore
	stepped  time.Duration
	reporter *Reporter
	v2s      []mc.UsageReportV2
	v1s      []mc.UsageReport
	mu       sync.Mutex
}

type memoryStore struct{ sequence, end int64 }

func (m *memoryStore) Load() int64                   { return m.sequence }
func (m *memoryStore) Save(sequence int64) error     { m.sequence = sequence; return nil }
func (m *memoryStore) LoadPeriodEnd() int64          { return m.end }
func (m *memoryStore) SavePeriodEnd(end int64) error { m.end = end; return nil }

var benchStart = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

func newBench(t *testing.T, role string, start time.Time) *bench {
	t.Helper()
	b := &bench{t: t, now: start, v2: true, role: role, store: &memoryStore{}}
	b.key, _ = NewKey()
	b.start()
	return b
}

func (b *bench) start() {
	b.t.Helper()
	reporter, err := New(Config{WorkloadID: "wl-1", SessionID: "msn_bench", NodeID: "node-1", WorkerID: "worker-1", Role: b.role,
		Now: func() time.Time { return b.now }, Mono: func() time.Duration { return b.now.Add(-b.stepped).Sub(benchStart) }, Sequences: b.store, Features: func() (bool, bool) { return b.v2, false }, Sink: b.sink}, b.key)
	if err != nil {
		b.t.Fatal(err)
	}
	b.reporter = reporter
}

func (b *bench) sink(message mc.UsageReportMessage) error {
	if b.fail {
		return errors.New("queue full")
	}
	public := b.key.Public().(ed25519.PublicKey)
	if message.SchemaVersion == mc.UsageReportV2Schema {
		report, err := mc.DecodeUsageReportV2(message.Report, public)
		if err != nil || mc.ValidateUsageReportV2Message(message) != nil {
			b.t.Fatalf("v2 report refused: %v", err)
		}
		if encoded, _ := mc.MarshalWire(message); len(encoded) > 1<<20 {
			b.t.Fatalf("a message of %d bytes", len(encoded))
		}
		b.v2s = append(b.v2s, report)
		return nil
	}
	report, err := mc.DecodeUsageReport(message.Report, public)
	if err != nil {
		b.t.Fatalf("v1 report refused: %v", err)
	}
	b.v1s = append(b.v1s, report)
	return nil
}

func (b *bench) run(seconds int, each func(second int)) {
	for second := range seconds {
		if each != nil {
			each(second)
		}
		b.now = b.now.Add(time.Second)
		b.reporter.tick()
	}
}

func (b *bench) usage(id string) (sum mc.UsageConnectionV2, intervals []mc.UsageInterval) {
	b.t.Helper()
	var classMS, classBytes mc.ClassAmounts
	reached := int64(0)
	for _, report := range b.v2s {
		for _, row := range report.Connections {
			if row.ConnectionID != id {
				continue
			}
			sum.ConnectedMS += row.ConnectedMS
			sum.MediaMS += row.MediaMS
			sum.MediaBytes += row.MediaBytes
			sum.OverheadBytes += row.OverheadBytes
			sum.Ended = sum.Ended || row.Ended
			if row.ClassMS != nil {
				add(&classMS, *row.ClassMS)
				add(&classBytes, *row.ClassBytes)
			}
			list := []mc.UsageInterval{{row.StartMS, row.EndMS}}
			if row.Intervals != nil {
				list = *row.Intervals
			}
			for _, interval := range list {
				if interval[1] == interval[0] {
					continue
				}
				if interval[0] < reached {
					b.t.Fatalf("%s: interval %v before %d", id, interval, reached)
				}
				reached = interval[1]
				intervals = append(intervals, interval)
			}
		}
	}
	sum.ClassMS, sum.ClassBytes = &classMS, &classBytes
	return sum, intervals
}

func add(to *mc.ClassAmounts, amounts mc.ClassAmounts) {
	to.Audio += amounts.Audio
	to.SD += amounts.SD
	to.HD += amounts.HD
	to.FHD += amounts.FHD
	to.UHD += amounts.UHD
}

func within(t *testing.T, what string, got, want int64) {
	t.Helper()
	if diff := max(got-want, want-got); diff*50 > want {
		t.Fatalf("%s: %d, truth %d (more than 2 %%)", what, got, want)
	}
}

func participant(reporter *Reporter, nonce, transport string) *Connection {
	identity, kind := "user-"+nonce, mc.KindHuman
	direction := DirectionEgress
	if transport == TransportWHIP {
		direction = DirectionIngress
	}
	return reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Kind: &kind, Direction: direction, Transport: transport, Detached: true})
}

func TestSilentCall(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(-31*time.Minute-400*time.Millisecond))
	var connections []*Connection
	for index := range 10 {
		connection := participant(b.reporter, fmt.Sprintf("nonce-silent-%08d", index), TransportWHEP)
		connection.Connect()
		connections = append(connections, connection)
	}
	b.run(7200, func(second int) {
		if second%600 == 0 {
			connections[0].AddRTP(60, 60, 0)
		}
	})
	for _, connection := range connections {
		connection.Close()
	}
	b.reporter.Flush()
	for index, connection := range connections {
		sum, intervals := b.usage(connection.ID())
		within(t, "connected", sum.ConnectedMS, 7_200_000)
		if mc.UnionMS(intervals) != sum.ConnectedMS || !sum.Ended {
			t.Fatalf("%d: %d ms in intervals, %d connected, ended %v", index, mc.UnionMS(intervals), sum.ConnectedMS, sum.Ended)
		}
		if index > 0 && sum.MediaMS != 0 || index == 0 && sum.MediaMS != 12_000 {
			t.Fatalf("media %d ms", sum.MediaMS)
		}
	}

	hours := map[int64]bool{}
	for index, report := range b.v2s {
		if report.Sequence != int64(index+1) || index > 0 && report.PeriodStartMS != b.v2s[index-1].PeriodEndMS {
			t.Fatalf("report %d: sequence %d, period %d after %d", index, report.Sequence, report.PeriodStartMS, b.v2s[max(index-1, 0)].PeriodEndMS)
		}
		if report.PeriodEndMS%hourMS == 0 {
			hours[report.PeriodEndMS] = true
		}
	}
	if len(hours) != 2 || len(b.v1s) != 0 {
		t.Fatalf("%d hours cut, %d v1 reports", len(hours), len(b.v1s))
	}
}

func TestClassesOfACall(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-classes-00001", TransportWHEP)
	class := ""
	connection.SetClassify(func(time.Time) string { return class })
	var truthMS, truthBytes mc.ClassAmounts
	var overhead int64
	phases := []struct {
		class   string
		seconds int
		bytes   int
	}{{mc.ClassHD, 600, 300_000}, {mc.ClassSD, 300, 60_000}, {mc.ClassAudio, 400, 6_000}, {"", 500, 0}, {mc.ClassFHD, 900, 500_000}, {mc.ClassUHD, 60, 900_000}}
	connection.Connect()
	for _, phase := range phases {
		class = phase.class
		b.run(phase.seconds, func(int) {
			if phase.bytes > 0 {
				connection.AddRTP(phase.bytes, phase.bytes, 1_000)
				truthMS.Add(phase.class, 1000)
				truthBytes.Add(phase.class, int64(phase.bytes))
			} else {
				connection.AddRTP(0, 0, 1_000)
			}
			overhead += 1_000
		})
	}
	connection.Close()
	b.reporter.Flush()
	sum, _ := b.usage(connection.ID())
	if sum.ConnectedMS != 2_760_000 || *sum.ClassMS != truthMS || *sum.ClassBytes != truthBytes || sum.OverheadBytes != overhead {
		t.Fatalf("%d ms, %+v (%+v), %+v (%+v), %d", sum.ConnectedMS, *sum.ClassMS, truthMS, *sum.ClassBytes, truthBytes, sum.OverheadBytes)
	}
}

func TestPublishers(t *testing.T) {
	b := newBench(t, mc.RoleIngest, benchStart.Add(59*time.Minute))
	identity := "stream_key:msk_00000000000000000000000000"
	truth := map[string]int64{}
	var all []*Connection
	for _, transport := range []string{TransportRTMP, TransportSRT, TransportRTMPS} {
		all = append(all, b.reporter.Open(ConnectionInfo{Identity: &identity, Direction: DirectionIngress, Transport: transport}))
	}
	whip := participant(b.reporter, "nonce-publisher-0001", TransportWHIP)
	never := participant(b.reporter, "nonce-publisher-0002", TransportWHIP)
	all = append(all, whip)
	whip.Connect()
	b.run(300, func(second int) {
		switch second {
		case 100:
			whip.Disconnect()
		case 130:
			whip.Connect()
		case 200:
			whip.Disconnect()
		}
		for _, connection := range all {
			connection.AddRTP(125_000, 125_000, 0)
		}
	})
	all[0].Close()
	b.run(60, nil)
	never.Close()
	whip.Close()
	b.now = b.now.Add(time.Millisecond)
	b.reporter.Flush()
	truth[all[0].ID()], truth[all[1].ID()], truth[all[2].ID()], truth[whip.ID()] = 300_000, 360_001, 360_001, 170_000
	for id, want := range truth {
		sum, intervals := b.usage(id)
		if sum.ConnectedMS != want || mc.UnionMS(intervals) != want || sum.MediaBytes != 300*125_000 || !sum.Ended {
			t.Fatalf("%s: %+v, want %d ms", id, sum, want)
		}
	}
	for _, report := range b.v2s {
		for _, row := range report.Connections {
			if row.ConnectionID == never.ID() {
				t.Fatal("a transport that never connected has a row")
			}
		}
	}
}

func TestListenerMovesBetweenRelays(t *testing.T) {
	lost, kept := newBench(t, mc.RoleRelay, benchStart), newBench(t, mc.RoleRelay, benchStart)
	first := participant(lost.reporter, "nonce-listener-0001", TransportWHEP)
	first.Connect()
	lost.run(130, func(int) { first.AddRTP(6_000, 6_000, 0) })

	kept.run(140, nil)
	second := participant(kept.reporter, "nonce-listener-0001", TransportWHEP)
	second.Connect()
	kept.run(460, func(int) { second.AddRTP(6_000, 6_000, 0) })
	second.Close()
	kept.reporter.Flush()
	_, a := lost.usage(first.ID())
	_, c := kept.usage(second.ID())
	if union := mc.UnionMS(append(a, c...)); union != 120_000+460_000 {
		t.Fatal(union)
	}
}

func TestRestartWithinAnAttempt(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(58*time.Minute))
	connect := func(nonce string) *Connection {
		connection := participant(b.reporter, nonce, TransportWHEP)
		connection.Connect()
		return connection
	}
	seen := map[string]bool{}
	var truth, total int64
	for restart := range 4 {
		connection := connect(fmt.Sprintf("nonce-restart-%06d", restart))
		if seen[connection.ID()] {
			t.Fatal("a connection id came twice")
		}
		seen[connection.ID()] = true
		b.run(150+restart*7, func(int) { connection.AddRTP(1000, 1000, 0) })
		truth += int64(150+restart*7) * 1000

		b.now = b.now.Add(2 * time.Second)
		if restart == 1 {
			b.now = b.now.Add(-time.Minute)
		}
		b.start()
	}
	for id := range seen {
		sum, _ := b.usage(id)
		total += sum.ConnectedMS

		if sum.MediaBytes > sum.ConnectedMS+30_000 {
			t.Fatalf("%+v", sum)
		}
	}
	if total > truth || truth-total > 4*60_000 {
		t.Fatalf("%d ms of %d", total, truth)
	}
	for index, report := range b.v2s {
		if report.Sequence != int64(index+1) || index > 0 && report.PeriodStartMS < b.v2s[index-1].PeriodEndMS {
			t.Fatalf("report %d repeats an instant or a sequence: %+v", index, report)
		}
	}
}

func TestSwitchMidHour(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(57*time.Minute+10*time.Second))
	b.v2 = false
	connection := participant(b.reporter, "nonce-switch-000001", TransportWHEP)
	connection.Connect()
	b.run(600, func(second int) {
		connection.AddRTP(1000, 900, 50)
		switch second {
		case 90, 420:
			b.v2 = true
		case 165:
			b.v2 = false
		case 175:
			b.v2 = true
		case 300:
			b.v2 = false
		}
	})
	b.reporter.Flush()
	type period struct{ sequence, start, end int64 }
	var periods []period
	var v1Bytes, v2Bytes int64
	for _, report := range b.v1s {
		periods = append(periods, period{report.Sequence, report.PeriodStartMS, report.PeriodEndMS})
		for _, row := range report.Connections {
			if row.ConnectionID != connection.ID() {
				t.Fatal("another connection id in v1")
			}
			v1Bytes += row.Bytes
		}
	}
	for _, report := range b.v2s {
		periods = append(periods, period{report.Sequence, report.PeriodStartMS, report.PeriodEndMS})
		v2Bytes += report.Totals.EgressMediaBytes
	}
	if len(b.v1s) == 0 || len(b.v2s) == 0 {
		t.Fatal("no switch")
	}
	ordered := make([]period, len(periods))
	for _, p := range periods {
		if p.sequence < 1 || p.sequence > int64(len(periods)) || ordered[p.sequence-1].sequence != 0 {
			t.Fatalf("sequence %d of %d", p.sequence, len(periods))
		}
		ordered[p.sequence-1] = p
	}
	var covered int64
	for index, p := range ordered {
		if index > 0 && p.start != ordered[index-1].end {
			t.Fatalf("period %d starts at %d after %d", index, p.start, ordered[index-1].end)
		}
		covered += p.end - p.start
	}

	if covered < 600_000 || covered > 600_001 || v1Bytes/1000+v2Bytes/900 != 600 {
		t.Fatalf("%d ms, %d v1 bytes, %d v2 bytes", covered, v1Bytes, v2Bytes)
	}

	sum, _ := b.usage(connection.ID())
	if sum.ConnectedMS >= 600_000 || sum.ConnectedMS < 200_000 {
		t.Fatal(sum.ConnectedMS)
	}
}

func TestEventsAroundACut(t *testing.T) {
	b := newBench(t, mc.RoleEdge, benchStart.Add(-30*time.Second))
	nonce, identity := "nonce-around-00001", "user-1"
	open := func() *Connection {
		return b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
			RequestTargetMS: 6_000, Versions: OnlyV2})
	}
	link := mc.NodeIdentityPrefix + "shield-1"
	stream := b.reporter.Open(ConnectionInfo{Identity: &link, Direction: DirectionEgress, Transport: TransportChild})
	late := b.reporter.Open(ConnectionInfo{Identity: &link, Direction: DirectionEgress, Transport: TransportChild, Detached: true})
	b.run(29, nil)
	player := open()
	arrived := b.reporter.NowMS()
	b.now = b.now.Add(1200 * time.Millisecond)
	stream.Close()
	b.reporter.tick()
	player.Begin(arrived)
	player.Finish(b.reporter.NowMS(), 100, mc.ClassSD, true)
	late.mu.Lock()
	late.presence.(*transport).connect(arrived)
	late.mu.Unlock()
	b.run(60, nil)
	if len(b.v2s) != 2 || b.v2s[0].PeriodEndMS != benchStart.UnixMilli() {
		t.Fatalf("%d reports", len(b.v2s))
	}
	ended := 0
	for index, report := range b.v2s {
		for _, row := range report.Connections {
			if row.ConnectionID == stream.ID() && row.Ended {
				ended++
				if index != 1 || row.ConnectedMS != 200 {
					t.Fatalf("report %d: %+v", index, row)
				}
			}
			if (row.ConnectionID == player.ID() || row.ConnectionID == late.ID()) && (index != 1 || row.StartMS != benchStart.UnixMilli()) {
				t.Fatalf("report %d: %+v", index, row)
			}
		}
	}
	if sum, _ := b.usage(player.ID()); ended != 1 || sum.ConnectedMS == 0 || b.reporter.Refused() != 0 {
		t.Fatalf("%d last rows, %+v, %d refused", ended, sum, b.reporter.Refused())
	}
}

func TestV1WithoutAnnouncement(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(-30*time.Second))
	b.v2 = false
	connection := participant(b.reporter, "nonce-v1-0000000001", TransportWHEP)
	b.run(60, func(int) { connection.AddRTP(1200, 1000, 0) })
	if len(b.v2s) != 0 || len(b.v1s) != 1 {
		t.Fatalf("%d v2, %d v1", len(b.v2s), len(b.v1s))
	}
	report := b.v1s[0]
	if report.PeriodEndMS-report.PeriodStartMS != 60_000 || len(report.Connections) != 1 || report.Connections[0].Bytes != 72_000 ||
		report.Connections[0].MediaMS != 60_000 || report.Totals != (mc.UsageTotals{EgressBytes: 72_000, ConnectionMS: 60_000}) {
		encoded, _ := json.Marshal(report)
		t.Fatalf("%s", encoded)
	}
}

func TestProofOnce(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-proof-0000001", TransportWHEP)
	key := mc.UsageSealKey{KeyID: "usk-1", PublicKey: "hSDwCYkwp1R0i33ctD73Wg2_Og0mOBr066SpjqqbTmo"}
	connection.proof = b.reporter.TokenProof("bmt1.token", &mc.UsageSettings{SealKeys: []mc.UsageSealKey{key}}, connection.ID(), "nonce-proof-0000001", b.reporter.NowMS())
	connection.Connect()
	b.fail = true
	b.run(60, nil)
	b.fail = false
	b.run(180, nil)
	proofs := 0
	for index, report := range b.v2s {
		if report.Connections[0].Proof != nil {
			proofs++
			if index != 0 || report.Connections[0].Proof.VerifiedMS != benchStart.UnixMilli() {
				t.Fatalf("report %d: %+v", index, report.Connections[0].Proof)
			}
		}
	}
	if proofs != 1 || b.v2s[0].Sequence != 2 {
		t.Fatalf("%d proofs, first sequence %d", proofs, b.v2s[0].Sequence)
	}
}

func TestNodePause(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-pause-0000001", TransportWHEP)
	connection.Connect()
	b.run(30, nil)
	b.now, b.stepped = b.now.Add(2*time.Hour), b.stepped+2*time.Hour
	b.run(60, nil)
	b.reporter.Flush()
	sum, intervals := b.usage(connection.ID())
	if sum.ConnectedMS != 90_000 || mc.UnionMS(intervals) != 90_000 {
		t.Fatal(sum.ConnectedMS, intervals)
	}
	if b.v2s[0].PeriodEndMS%hourMS != 0 {
		t.Fatalf("the hour passed in the pause is not cut: %+v", b.v2s[0])
	}
}

func TestSplitPeriod(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	seal := &mc.UsageSettings{SealKeys: []mc.UsageSealKey{{KeyID: "usk-1", PublicKey: "hSDwCYkwp1R0i33ctD73Wg2_Og0mOBr066SpjqqbTmo"}}}
	token := string(make([]byte, 3000))
	for index := range 1500 {
		nonce := fmt.Sprintf("nonce-split-%08d", index)
		connection := participant(b.reporter, nonce, TransportWHEP)
		connection.proof = b.reporter.TokenProof(token, seal, connection.ID(), nonce, b.reporter.NowMS())
		connection.Connect()
	}
	b.run(60, nil)
	rows, proofs := map[string]bool{}, 0
	for _, report := range b.v2s {
		if report.PeriodStartMS != benchStart.UnixMilli() {
			t.Fatal("another period")
		}
		for _, row := range report.Connections {
			if rows[row.ConnectionID] {
				t.Fatal("a row twice in a period")
			}
			rows[row.ConnectionID] = true
			if row.Proof != nil {
				proofs++
			}
		}
	}
	if len(b.v2s) < 8 || len(rows) != 1500 || proofs != 1500 {
		t.Fatalf("%d reports, %d rows, %d proofs", len(b.v2s), len(rows), proofs)
	}
}

func TestRefusedRows(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	good := participant(b.reporter, "nonce-good-00000001", TransportWHEP)
	bad := participant(b.reporter, "bad nonce", TransportWHEP)
	looks := participant(b.reporter, "nonce-looks-0000001", TransportWHEP)

	identity := "bsk_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	looks.info.Identity = &identity
	for _, connection := range []*Connection{good, bad, looks} {
		connection.Connect()
	}
	b.run(60, nil)
	if len(b.v2s) != 1 || len(b.v2s[0].Connections) != 2 || b.reporter.Refused() != 1 {
		t.Fatalf("%d reports, %d refused", len(b.v2s), b.reporter.Refused())
	}

	b.reporter.config.WorkerID = "bsk_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	b.run(60, nil)
	b.reporter.config.WorkerID = "worker-1"
	b.run(60, nil)
	if len(b.v2s) != 2 || b.v2s[1].Sequence != 2 {
		t.Fatalf("%d reports", len(b.v2s))
	}
}

func TestLinksAndRenditions(t *testing.T) {
	b := newBench(t, mc.RoleTranscode, benchStart)
	parent, child := mc.NodeIdentityPrefix+"ingest-1", mc.NodeIdentityPrefix+"package-1"
	upstream := b.reporter.Open(ConnectionInfo{Identity: &parent, Direction: DirectionIngress, Transport: TransportUpstream, Detached: true})
	down := b.reporter.Open(ConnectionInfo{Identity: &child, Direction: DirectionEgress, Transport: TransportChild, Detached: true})
	b.run(5, nil)
	upstream.Connect()
	down.Connect()
	b.run(175, func(int) {
		upstream.AddRTP(1000, 1000, 10)
		down.AddRTP(900, 900, 0)
		for range 3 {
			b.reporter.AddRendition("720p", mc.ClassHD, 333_333*time.Microsecond)
		}
		b.reporter.AddRendition("audio", mc.ClassAudio, time.Second)
	})
	b.reporter.Flush()
	sum, intervals := b.usage(upstream.ID())
	if sum.MediaBytes != 175_000 || sum.OverheadBytes != 1750 || sum.MediaMS != 0 || mc.UnionMS(intervals)/10 != 17_500 {
		t.Fatalf("%+v %v", sum, intervals)
	}
	totals := map[string]int64{}
	for _, report := range b.v2s {
		if report.Renditions == nil {
			t.Fatal("no renditions")
		}
		for _, rendition := range *report.Renditions {
			totals[rendition.RenditionID] += rendition.MediaMS
		}
	}
	if totals["audio"] != 175_000 || totals["720p"] != 174_999 {
		t.Fatal(totals)
	}
}

func TestFlappingConnection(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	connection := participant(b.reporter, "nonce-flapping-0001", TransportWHEP)
	connection.Connect()
	b.run(60, func(second int) {
		switch second % 4 {
		case 1:
			connection.Disconnect()
		case 3:
			connection.Connect()
		}
	})
	if len(b.v2s) != 1 {
		t.Fatal(len(b.v2s))
	}
	row := b.v2s[0].Connections[0]
	if row.ConnectedMS != 30_000 || row.Intervals == nil || len(*row.Intervals) != mc.UsageIntervalsMax {
		t.Fatalf("%+v", row)
	}
	if got := limitClasses(mc.ClassAmounts{Audio: 10, SD: 20, HD: 30}, 35); got != (mc.ClassAmounts{SD: 5, HD: 30}) {
		t.Fatal(got)
	}
}

func TestRequestRows(t *testing.T) {
	b := newBench(t, mc.RoleEdge, benchStart)
	nonce, identity := "nonce-hls-000000001", "user-1"
	connection := b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
		RequestTargetMS: 6_000, Versions: OnlyV2})
	b.run(52, func(second int) {
		if second%4 == 0 && second < 40 {
			at := b.reporter.NowMS()
			connection.Begin(at)
			connection.Finish(at+500, 1_000_000, mc.ClassFHD, true)
		}
	})
	connection.CloseExpired()
	b.run(10, nil)
	b.run(60, nil)
	sum, intervals := b.usage(connection.ID())
	if !reflect.DeepEqual(intervals, []mc.UsageInterval{{benchStart.UnixMilli(), benchStart.UnixMilli() + 42_500}}) || sum.MediaBytes != 10_000_000 ||
		!sum.Ended || sum.ClassMS.FHD != sum.MediaMS || sum.MediaMS < 41_000 {
		t.Fatalf("%+v %v", sum, intervals)
	}
	if len(b.v2s) != 2 || b.v2s[1].Connections != nil && len(b.v2s[1].Connections) != 0 {
		t.Fatalf("a row after the last: %+v", b.v2s[1].Connections)
	}

	second := b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
		RequestTargetMS: 6_000, Versions: OnlyV2})
	b.run(50, nil)
	at := b.reporter.NowMS()
	second.Begin(at)
	second.Finish(at, 10, mc.ClassAudio, false)
	b.run(60, nil)
	second.CloseExpired()
	b.run(60, nil)
	last := b.v2s[len(b.v2s)-1].Connections
	if len(last) != 1 || !last[0].Ended || last[0].StartMS != b.v2s[len(b.v2s)-1].PeriodStartMS || last[0].EndMS != last[0].StartMS || last[0].ConnectedMS != 0 {
		t.Fatalf("%+v", last)
	}
}
