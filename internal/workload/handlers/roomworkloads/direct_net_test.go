package roomworkloads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type netOptions struct {
	workloadID string
	expiresIn  time.Duration
	server     *NetServer
	tune       func(*DirectNetHandler)
}

type netHarness struct {
	t        *testing.T
	runtime  contracts.RoomNetRuntime
	server   *NetServer
	cancel   context.CancelFunc
	progress chan contracts.NetProgressDetails

	reportedAt chan time.Time
	done       chan streamOutcome
}

func newTestNetServer(t *testing.T) *NetServer {
	t.Helper()
	server := NewNetServer(NetServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseAddress: "127.0.0.1:{port}"})
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func netSpec(workloadID, source string, targets []string, details contracts.NetUnitDetails, expiresAt time.Time) domain.Spec {
	identity := contracts.RoomWorkloadIdentity{WorkloadID: workloadID, Kind: domain.KindRoomNet, RoomID: "room-1",
		ChannelID: "channel-1", SourceMemberID: source, TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1,
		UnitID: workloadID + "/unit-1", Epoch: 1, Attempt: 1, WorkerID: "worker-1", ExpiresAt: expiresAt}
	workerTargets := make([]contracts.RoomWorkerTarget, 0, len(targets))
	for _, member := range targets {
		workerTargets = append(workerTargets, contracts.RoomWorkerTarget{MemberID: member, Path: contracts.RoomPathLease{
			PathID: member, Role: "target", TargetMemberID: member, Protocol: contracts.RoomNetPathProtocol,
			Endpoints: []contracts.HTTPEndpoint{{URL: "https://worker.invalid/" + member}}, ExpiresAt: expiresAt}})
	}
	payload, _ := json.Marshal(contracts.RoomWorkerSpec[contracts.NetUnitDetails]{Schema: contracts.RoomWorkloadSchema,
		Identity: identity, Source: contracts.RoomPathLease{PathID: "source", Role: "source", Protocol: contracts.RoomNetPathProtocol,
			Endpoints: []contracts.HTTPEndpoint{{URL: "https://worker.invalid/source"}}, ExpiresAt: expiresAt},
		Targets: workerTargets, Details: details})
	return domain.Spec{WorkloadID: "room-" + workloadID, AttemptID: "epoch-1-attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindRoomNet, Class: domain.ClassSession, Payload: payload}
}

func validNetDetails() contracts.NetUnitDetails {
	return contracts.NetUnitDetails{SessionID: "net-1", Protocol: contracts.RoomNetDatagramProtocol, HeartbeatTimeoutMS: 30_000}
}

func withNetDetails(mutate func(*contracts.NetUnitDetails)) contracts.NetUnitDetails {
	details := validNetDetails()
	mutate(&details)
	return details
}

func startNet(t *testing.T, options netOptions) *netHarness {
	t.Helper()
	if options.workloadID == "" {
		options.workloadID = "net-1"
	}
	if options.expiresIn == 0 {
		options.expiresIn = time.Minute
	}
	server := options.server
	if server == nil {
		server = newTestNetServer(t)
	}
	handler := NewDirectNetHandler(server)
	handler.checkInterval, handler.progressInterval, handler.progressGap = 10*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
	if options.tune != nil {
		options.tune(handler)
	}
	spec := netSpec(options.workloadID, "alice", []string{"bob"}, validNetDetails(), time.Now().UTC().Add(options.expiresIn))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	progress := make(chan contracts.NetProgressDetails, 1024)
	reportedAt := make(chan time.Time, 1024)
	ctx = workloadprogress.WithReporter(ctx, func(values map[string]string) {
		var details contracts.NetProgressDetails
		if err := json.Unmarshal([]byte(values["room_progress_details"]), &details); err != nil {
			t.Errorf("progress details: %v", err)
			return
		}
		if details.Runtime == nil {
			select {
			case reportedAt <- time.Now():
			default:
			}
		}
		select {
		case progress <- details:
		default:
		}
	})
	done := make(chan streamOutcome, 1)
	go func() {
		result, err := handler.Execute(ctx, spec)
		done <- streamOutcome{result, err}
	}()
	var first contracts.NetProgressDetails
	select {
	case first = <-progress:
	case outcome := <-done:
		t.Fatalf("relay ended before reporting its runtime: %v", outcome.err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay runtime was not reported")
	}
	if first.Runtime == nil {
		t.Fatalf("first report is not the runtime: %+v", first)
	}
	return &netHarness{t: t, runtime: *first.Runtime, server: server, cancel: cancel, progress: progress,
		reportedAt: reportedAt, done: done}
}

func (h *netHarness) token(member string) string {
	switch member {
	case "alice":
		return h.runtime.SourceAccessToken
	case h.runtime.TargetAccessTokens[0].TargetMemberID:
		return h.runtime.TargetAccessTokens[0].AccessToken
	}
	h.t.Fatalf("no token for %s", member)
	return ""
}

func (h *netHarness) outcome() streamOutcome {
	h.t.Helper()
	select {
	case outcome := <-h.done:
		return outcome
	case <-time.After(5 * time.Second):
		h.t.Fatal("relay did not end")
		return streamOutcome{}
	}
}

func (h *netHarness) waitCounters(ok func(contracts.NetProgressDetails) bool) contracts.NetProgressDetails {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case details := <-h.progress:
			if details.Runtime == nil && ok(details) {
				return details
			}
		case <-deadline:
			h.t.Fatal("expected counters were not reported")
			return contracts.NetProgressDetails{}
		}
	}
}

func netClientTLS(runtime contracts.RoomNetRuntime) *tls.Config {
	return &tls.Config{ServerName: workertls.ServerName(runtime.TLSCertificateSHA256), NextProtos: []string{contracts.RoomNetALPN},
		MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != runtime.TLSCertificateSHA256 {
				return errors.New("certificate does not match the pin")
			}
			return nil
		}}
}

func dialNet(t *testing.T, runtime contracts.RoomNetRuntime, hello netHello) (*quic.Conn, netWelcome, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, runtime.QUICAddress, netClientTLS(runtime),
		&quic.Config{EnableDatagrams: true, InitialPacketSize: 1452, MaxIdleTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return conn, netWelcome{}, err
	}
	encoded, _ := json.Marshal(hello)
	if _, err := stream.Write(encoded); err != nil {
		return conn, netWelcome{}, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	var welcome netWelcome
	if err := json.NewDecoder(stream).Decode(&welcome); err != nil {
		return conn, netWelcome{}, err
	}
	return conn, welcome, nil
}

func joinNet(t *testing.T, h *netHarness, member string) *quic.Conn {
	t.Helper()
	conn, welcome, err := dialNet(t, h.runtime, netHello{Token: h.token(member)})
	if err != nil {
		t.Fatalf("%s not admitted: %v", member, err)
	}
	if welcome.MemberID != member || welcome.WorkloadID != h.runtime.WorkloadID ||
		welcome.MaxDatagramBytes != contracts.RoomNetMaxDatagramBytes {
		t.Fatalf("welcome = %+v", welcome)
	}
	return conn
}

func closeCode(t *testing.T, conn *quic.Conn) quic.ApplicationErrorCode {
	t.Helper()
	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the Worker did not close the connection")
	}
	var application *quic.ApplicationError
	if !errors.As(context.Cause(conn.Context()), &application) || !application.Remote {
		t.Fatalf("connection ended with %v, not an application close by the Worker", context.Cause(conn.Context()))
	}
	return application.ErrorCode
}

func record(size int, fill byte) []byte {
	value := bytes.Repeat([]byte{fill}, size)
	value[0] = 0x01
	return value
}

func receive(t *testing.T, conn *quic.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := conn.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("no datagram relayed: %v", err)
	}
	return data
}

func expectNothing(t *testing.T, conn *quic.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if data, err := conn.ReceiveDatagram(ctx); err == nil {
		t.Fatalf("unexpected datagram of %d bytes", len(data))
	}
}

func direction(details contracts.NetProgressDetails, from string) contracts.RoomNetDirectionCounters {
	counters := details.Counters()
	if from == "alice" {
		return counters.SourceToTarget
	}
	return counters.TargetToSource
}

func netTargetState(details contracts.NetProgressDetails) string {
	if len(details.Targets) != 1 || details.Targets[0].TargetMemberID != "bob" {
		return ""
	}
	return details.Targets[0].State
}

func netResult(t *testing.T, outcome streamOutcome) contracts.NetResultDetails {
	t.Helper()
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	var details contracts.NetResultDetails
	if err := json.Unmarshal([]byte(outcome.result.Outputs["room_result_details"]), &details); err != nil {
		t.Fatal(err)
	}
	if err := contracts.ValidateRoomNetResult(details, "bob"); err != nil {
		t.Fatalf("result %+v: %v", details, err)
	}
	return details
}

func TestDirectNetRuntimeNamesThePair(t *testing.T) {
	h := startNet(t, netOptions{})
	runtime := h.runtime
	if runtime.SchemaVersion != contracts.RoomNetRuntimeSchema || runtime.Capability != contracts.RoomNetDirectCapability ||
		runtime.Transport != contracts.RoomNetQUICTransport || runtime.ALPN != contracts.RoomNetALPN ||
		runtime.MaxDatagramBytes != 1313 || !strings.HasPrefix(runtime.QUICAddress, "127.0.0.1:") ||
		runtime.QUICAddress == "127.0.0.1:0" || runtime.SourceAccessToken == "" || len(runtime.TargetAccessTokens) != 1 {
		t.Fatalf("runtime = %+v", runtime)
	}
	if runtime.TargetAccessTokens[0].TargetMemberID != "bob" || runtime.TargetAccessTokens[0].AccessToken == runtime.SourceAccessToken {
		t.Fatalf("target tokens = %+v", runtime.TargetAccessTokens)
	}
}

func TestDirectNetForwardsDatagramsUnchangedBothWays(t *testing.T) {
	h := startNet(t, netOptions{})
	alice := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	h.waitCounters(func(details contracts.NetProgressDetails) bool {
		return netTargetState(details) == contracts.RoomNetTargetActive
	})

	full := record(contracts.RoomNetMaxDatagramBytes, 0xa5)
	for index := 1; index < len(full); index++ {
		full[index] = byte(index * 7)
	}
	if err := alice.SendDatagram(full); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, bob); !bytes.Equal(got, full) {
		t.Fatal("bob did not receive alice's record unchanged")
	}
	small := record(contracts.RoomNetMinDatagramBytes, 0x5a)
	if err := bob.SendDatagram(small); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, alice); !bytes.Equal(got, small) {
		t.Fatal("alice did not receive bob's record unchanged")
	}

	details := h.waitCounters(func(details contracts.NetProgressDetails) bool {
		return direction(details, "alice").Packets == 1 && direction(details, "bob").Packets == 1
	})
	if got := direction(details, "alice"); got.Bytes != int64(len(full)) || got.Dropped != 0 {
		t.Fatalf("alice→bob = %+v", got)
	}
	if got := direction(details, "bob"); got.Bytes != int64(len(small)) || got.Dropped != 0 {
		t.Fatalf("bob→alice = %+v", got)
	}
	if err := contracts.ValidateRoomNetProgress(details, "bob"); err != nil {
		t.Fatal(err)
	}
}

func TestDirectNetDropsWhileThePeerIsAbsent(t *testing.T) {
	h := startNet(t, netOptions{})
	alice := joinNet(t, h, "alice")
	if err := alice.SendDatagram(record(100, 1)); err != nil {
		t.Fatal(err)
	}
	h.waitCounters(func(details contracts.NetProgressDetails) bool {
		return direction(details, "alice").Dropped == 1 && direction(details, "alice").Packets == 0 &&
			netTargetState(details) == contracts.RoomNetTargetJoining
	})
	bob := joinNet(t, h, "bob")
	if err := alice.SendDatagram(record(100, 2)); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, bob); got[1] != 2 {
		t.Fatal("bob received the dropped record")
	}
}

func TestDirectNetDropsRecordsOutOfBounds(t *testing.T) {
	h := startNet(t, netOptions{})
	alice := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	if err := alice.SendDatagram(record(contracts.RoomNetMaxDatagramBytes+1, 3)); err != nil {
		t.Fatalf("the client could not send an oversize record: %v", err)
	}
	if err := alice.SendDatagram(record(contracts.RoomNetMinDatagramBytes-1, 4)); err != nil {
		t.Fatal(err)
	}
	h.waitCounters(func(details contracts.NetProgressDetails) bool { return direction(details, "alice").Dropped == 2 })
	expectNothing(t, bob)
	if err := alice.SendDatagram(record(64, 5)); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, bob); len(got) != 64 {
		t.Fatalf("relayed %d bytes", len(got))
	}
}

func TestDirectNetRefusesAnUnknownToken(t *testing.T) {
	h := startNet(t, netOptions{})
	token, _ := newAccessToken()
	conn, _, err := dialNet(t, h.runtime, netHello{Token: token})
	if err == nil {
		t.Fatal("an unknown token was admitted")
	}
	if code := closeCode(t, conn); code != NetCloseUnauthorized {
		t.Fatalf("close code = %d", code)
	}
}

func TestDirectNetRefusesATokenNamedForAnotherWorkload(t *testing.T) {
	server := newTestNetServer(t)
	first := startNet(t, netOptions{workloadID: "net-1", server: server})
	second := startNet(t, netOptions{workloadID: "net-2", server: server})
	if first.runtime.QUICAddress != second.runtime.QUICAddress {
		t.Fatal("relays on one Worker share its listener")
	}
	conn, _, err := dialNet(t, second.runtime, netHello{Token: first.token("alice"), WorkloadID: "net-2"})
	if err == nil {
		t.Fatal("a token of net-1 was admitted to net-2")
	}
	if code := closeCode(t, conn); code != NetCloseUnauthorized {
		t.Fatalf("close code = %d", code)
	}

	alice1 := joinNet(t, first, "alice")
	bob2 := joinNet(t, second, "bob")
	if err := alice1.SendDatagram(record(80, 6)); err != nil {
		t.Fatal(err)
	}
	expectNothing(t, bob2)
	first.waitCounters(func(details contracts.NetProgressDetails) bool { return direction(details, "alice").Dropped == 1 })
}

func TestDirectNetRefusesAClientWithoutDatagrams(t *testing.T) {
	h := startNet(t, netOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, h.runtime.QUICAddress, netClientTLS(h.runtime), &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	if code := closeCode(t, conn); code != NetCloseProtocol {
		t.Fatalf("close code = %d", code)
	}
}

func TestDirectNetReplacesAMembersEarlierConnection(t *testing.T) {
	h := startNet(t, netOptions{})
	old := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	current := joinNet(t, h, "alice")
	if code := closeCode(t, old); code != NetCloseReplaced {
		t.Fatalf("close code = %d", code)
	}
	if err := bob.SendDatagram(record(90, 7)); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, current); got[1] != 7 {
		t.Fatal("the new connection did not receive bob's record")
	}
}

func TestDirectNetBoundsEachConnectionsRate(t *testing.T) {
	h := startNet(t, netOptions{tune: func(handler *DirectNetHandler) { handler.rate = netRate{perSecond: 1, burst: 2} }})
	alice := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	for index := range 6 {
		if err := alice.SendDatagram(record(64, byte(index))); err != nil {
			t.Fatal(err)
		}
	}
	details := h.waitCounters(func(details contracts.NetProgressDetails) bool {
		got := direction(details, "alice")
		return got.Packets+got.Dropped == 6
	})
	if got := direction(details, "alice"); got.Packets > 3 || got.Dropped < 3 {
		t.Fatalf("alice→bob = %+v", got)
	}
	_ = bob
}

func TestDirectNetRateSurvivesAReconnection(t *testing.T) {
	h := startNet(t, netOptions{tune: func(handler *DirectNetHandler) { handler.rate = netRate{perSecond: 0.1, burst: 3} }})
	bob := joinNet(t, h, "bob")
	for round := range 2 {
		alice := joinNet(t, h, "alice")
		h.waitCounters(func(details contracts.NetProgressDetails) bool {
			return netTargetState(details) == contracts.RoomNetTargetActive
		})
		for index := range 3 {
			if err := alice.SendDatagram(record(64, byte(round*3+index))); err != nil {
				t.Fatal(err)
			}
		}
		h.waitCounters(func(details contracts.NetProgressDetails) bool {
			got := direction(details, "alice")
			return got.Packets+got.Dropped == int64(3*(round+1))
		})
	}
	details := h.waitCounters(func(details contracts.NetProgressDetails) bool { return true })
	if got := direction(details, "alice"); got.Packets != 3 || got.Dropped != 3 {
		t.Fatalf("alice→bob over two connections = %+v, want the burst of 3 forwarded once", got)
	}
	_ = bob
}

func TestDirectNetSpacesMembershipReports(t *testing.T) {
	const gap = 200 * time.Millisecond
	h := startNet(t, netOptions{tune: func(handler *DirectNetHandler) {
		handler.progressInterval, handler.progressGap = time.Hour, gap
	}})
	start := time.Now()
	for range 8 {
		joinNet(t, h, "alice")
	}
	time.Sleep(3 * gap)
	var stamps []time.Time
	for drained := false; !drained; {
		select {
		case at := <-h.reportedAt:
			stamps = append(stamps, at)
		default:
			drained = true
		}
	}
	elapsed := time.Since(start)
	if len(stamps) == 0 {
		t.Fatal("a member that came was never reported")
	}
	if limit := int(elapsed/gap) + 2; len(stamps) > limit {
		t.Fatalf("%d reports in %v, at most %d expected", len(stamps), elapsed, limit)
	}
	for index := 1; index < len(stamps); index++ {
		if apart := stamps[index].Sub(stamps[index-1]); apart < gap-20*time.Millisecond {
			t.Fatalf("reports %d and %d only %v apart", index-1, index, apart)
		}
	}
}

func TestNetSessionCountsRecordsTheReceiverCannotTake(t *testing.T) {
	session, err := newNetSession("net-1", "alice", "bob", netRate{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	session.conns[1].Store(&quic.Conn{})
	for range netQueueLen + 10 {
		session.relay(0, record(64, 1))
	}
	if got := session.directions[0].dropped.Load(); got != 10 {
		t.Fatalf("dropped %d records past the queue, want 10", got)
	}
	session.conns[1].Store(nil)
	session.end("test")
	counters := session.counters().SourceToTarget
	if counters.Packets != 0 || counters.Dropped != netQueueLen+10 {
		t.Fatalf("counters after the end = %+v", counters)
	}
	session.relay(0, record(64, 2))
	if got := session.directions[0].dropped.Load(); got != netQueueLen+11 {
		t.Fatalf("a record after the end was not dropped: %d", got)
	}
}

type retryTrace struct{ retried *atomic.Bool }

func (t retryTrace) AddProducer() qlogwriter.Recorder { return t }
func (retryTrace) SupportsSchemas(string) bool        { return true }
func (retryTrace) Close() error                       { return nil }
func (t retryTrace) RecordEvent(event qlogwriter.Event) {
	if packet, ok := event.(qlog.PacketReceived); ok && packet.Header.PacketType == qlog.PacketTypeRetry {
		t.retried.Store(true)
	}
}

func dialQUIC(t *testing.T, address string, runtime contracts.RoomNetRuntime) (*quic.Conn, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var retried atomic.Bool
	conn, err := quic.DialAddr(ctx, address, netClientTLS(runtime),
		&quic.Config{EnableDatagrams: true, InitialPacketSize: 1452,
			Tracer: func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
				return retryTrace{retried: &retried}
			}})
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
	return conn, retried.Load()
}

func waitPendingHellos(t *testing.T, server *NetServer, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for server.pendingHellos() < count {
		if time.Now().After(deadline) {
			t.Fatalf("%d hello slots taken, want %d", server.pendingHellos(), count)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNetServerBoundsConnectionsAwaitingTheirHelloPerSource(t *testing.T) {
	server := newTestNetServer(t)
	server.maxPending, server.ipv4Limits = 4, []netPrefixLimit{{bits: 32, limit: 2}, {bits: 24, limit: 4}}
	server.helloTimeout = 500 * time.Millisecond
	h := startNet(t, netOptions{server: server})
	dial := func() *quic.Conn {
		conn, retried := dialQUIC(t, h.runtime.QUICAddress, h.runtime)
		if !retried {
			t.Fatal("the connection did not prove its source address with a Retry")
		}
		return conn
	}
	silent := []*quic.Conn{dial(), dial()}
	waitPendingHellos(t, server, 2)
	if code := closeCode(t, dial()); code != NetCloseProtocol {
		t.Fatalf("close code past the source's bound = %d", code)
	}
	for _, conn := range silent {
		if code := closeCode(t, conn); code != NetCloseProtocol {
			t.Fatalf("close code of a silent connection = %d", code)
		}
	}
	joinNet(t, h, "alice")
	if pending := server.pendingHellos(); pending != 0 {
		t.Fatalf("%d hello slots still taken", pending)
	}
}

func TestNetServerEvictsTheLargestHolderForAMemberOfAnotherNetwork(t *testing.T) {
	server := NewNetServer(NetServerConfig{ListenAddress: "[::]:0", AdvertiseAddress: "127.0.0.1:{port}"})
	t.Cleanup(func() { _ = server.Close() })
	server.maxPending = 3
	server.helloTimeout = 2 * time.Second
	h := startNet(t, netOptions{server: server})
	_, port, _ := net.SplitHostPort(h.runtime.QUICAddress)
	if probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback}); err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	} else {
		_ = probe.Close()
	}
	silent := make([]*quic.Conn, 0, 3)
	for range 3 {
		conn, _ := dialQUIC(t, h.runtime.QUICAddress, h.runtime)
		silent = append(silent, conn)
		waitPendingHellos(t, server, len(silent))
	}
	overIPv6 := h.runtime
	overIPv6.QUICAddress = net.JoinHostPort("::1", port)
	joinNet(t, &netHarness{t: t, runtime: overIPv6}, "alice")
	if code := closeCode(t, silent[0]); code != NetCloseProtocol {
		t.Fatalf("close code of the evicted connection = %d", code)
	}

	refill, _ := dialQUIC(t, h.runtime.QUICAddress, h.runtime)
	silent = append(silent, refill)
	waitPendingHellos(t, server, 3)
	newcomer, _ := dialQUIC(t, h.runtime.QUICAddress, h.runtime)
	if code := closeCode(t, newcomer); code != NetCloseProtocol {
		t.Fatalf("close code of a newcomer from the largest holder = %d", code)
	}
	for _, conn := range silent[1:] {
		if code := closeCode(t, conn); code != NetCloseProtocol {
			t.Fatalf("close code of a silent connection = %d", code)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for server.pendingHellos() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d hello slots still taken", server.pendingHellos())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func udpAddress(text string) net.Addr {
	return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(text))
}

func assertNoPendingHellos(t *testing.T, server *NetServer) {
	t.Helper()
	if server.pending != 0 || len(server.pendingByPrefix) != 0 || len(server.pendingByHolder) != 0 {
		t.Fatalf("slots left: %d, by prefix %v, holders %d", server.pending, server.pendingByPrefix, len(server.pendingByHolder))
	}
}

func TestNetServerReservesHelloSlotsPerNetwork(t *testing.T) {
	server := NewNetServer(NetServerConfig{})
	server.maxPending, server.ipv4Limits = 4, []netPrefixLimit{{bits: 32, limit: 2}, {bits: 24, limit: 3}}
	var held []*netPending
	reserve := func(text string) bool {
		pending, evicted, reason := server.reserveHello(udpAddress(text), nil)
		if evicted != nil {
			t.Fatalf("%s evicted a connection", text)
		}
		if reason == "" {
			held = append(held, pending)
		}
		return reason == ""
	}
	if !reserve("203.0.113.1:1000") || !reserve("203.0.113.1:1001") {
		t.Fatal("an address's slots were refused")
	}
	if reserve("203.0.113.1:1002") {
		t.Fatal("one address took more than its slots")
	}
	if !reserve("203.0.113.2:1000") {
		t.Fatal("another address of the /24 was refused")
	}
	if reserve("203.0.113.3:1000") {
		t.Fatal("one /24 took more than its slots")
	}
	if !reserve("198.51.100.7:1000") {
		t.Fatal("another network was refused while slots were free")
	}
	if !server.releaseHello(held[0]) || server.releaseHello(held[0]) {
		t.Fatal("a slot was not freed exactly once")
	}
	if !reserve("203.0.113.1:1003") {
		t.Fatal("a released slot was not given again")
	}
	for _, pending := range held[1:] {
		server.releaseHello(pending)
	}
	assertNoPendingHellos(t, server)

	server, held = NewNetServer(NetServerConfig{}), nil
	for host := range 4 {
		for port := range 8 {
			if !reserve(fmt.Sprintf("[2001:db8:1:%x::%x]:%d", host/2<<8|host%2, port+1, 1000+port)) {
				t.Fatalf("/64 %d: slot %d was refused", host, port)
			}
		}
	}
	if reserve("[2001:db8:1:1::1]:1000") {
		t.Fatal("one /64 took more than its slots")
	}
	if reserve("[2001:db8:1:2::1]:1000") {
		t.Fatal("one /56 took more than its slots")
	}
	if reserve("[2001:db8:1:200::1]:1000") {
		t.Fatal("one /48 took more than its slots")
	}
	if !reserve("[2001:db8:2::1]:1000") {
		t.Fatal("another /48 was refused")
	}
	if !reserve("[::ffff:203.0.113.5]:1000") || held[len(held)-1].prefixes[0] != netip.MustParsePrefix("203.0.113.5/32") {
		t.Fatalf("an IPv4-mapped source is %v", held[len(held)-1].prefixes)
	}
	for _, pending := range held {
		server.releaseHello(pending)
	}
	assertNoPendingHellos(t, server)
}

func TestNetServerEvictsTheLargestHolderWhenFull(t *testing.T) {
	server := NewNetServer(NetServerConfig{})
	server.maxPending = 50
	reserve := func(text string) (*netPending, *netPending, bool) {
		pending, evicted, reason := server.reserveHello(udpAddress(text), nil)
		return pending, evicted, reason == ""
	}
	var attacker, operator []*netPending
	for host := range 3 {
		for port := range min(8, 20-8*host) {
			pending, _, ok := reserve(fmt.Sprintf("[2001:db8:a:%x::1]:%d", host<<8, 1000+port))
			if !ok {
				t.Fatalf("attacker slot %d/%d refused", host, port)
			}
			attacker = append(attacker, pending)
		}
	}
	for host := range 4 {
		for port := range min(8, 30-8*host) {
			pending, _, ok := reserve(fmt.Sprintf("198.51.100.%d:%d", host+1, 1000+port))
			if !ok {
				t.Fatalf("operator slot %d/%d refused", host, port)
			}
			operator = append(operator, pending)
		}
	}
	member, evicted, ok := reserve("192.0.2.9:1000")
	if !ok || evicted != operator[0] || evicted.held {
		t.Fatalf("the member's slot = %v, evicted %v; want the largest holder's oldest", ok, evicted)
	}
	if server.releaseHello(evicted) {
		t.Fatal("an evicted connection's slot was freed twice")
	}
	operator = operator[1:]

	for round := range 40 {
		pending, evicted, ok := reserve(fmt.Sprintf("[2001:db8:a:%x::1]:1000", 0x300+round))
		if ok {
			if evicted != nil && evicted.holder() == pending.holder() {
				t.Fatalf("round %d: the attacker evicted its own network", round)
			}
			attacker = append(attacker, pending)
		}
		pending, evicted, ok = reserve(fmt.Sprintf("[2001:db8:%x::1]:1000", 0x100+round))
		if !ok {
			t.Fatalf("round %d: a member of another network was kept out", round)
		}
		if evicted != nil && evicted.holder() == pending.holder() {
			t.Fatalf("round %d: the member evicted its own network", round)
		}
		server.releaseHello(pending)
	}
	if held := server.pendingByPrefix[netip.MustParsePrefix("2001:db8:a::/48")]; held > 32 {
		t.Fatalf("the attacker's /48 holds %d slots, past its bound", held)
	}
	server.releaseHello(member)
	for _, pending := range append(attacker, operator...) {
		server.releaseHello(pending)
	}
	assertNoPendingHellos(t, server)

	server = NewNetServer(NetServerConfig{})
	server.maxPending = 4
	var held []*netPending
	for _, text := range []string{"203.0.113.1:1000", "198.51.100.1:1000", "203.0.113.1:1001", "198.51.100.1:1001"} {
		pending, _, ok := reserve(text)
		if !ok {
			t.Fatalf("%s was refused", text)
		}
		held = append(held, pending)
	}
	if _, evicted, ok := reserve("198.51.100.2:1000"); ok || evicted != nil {
		t.Fatal("a newcomer from a largest holder took a slot")
	}
	pending, evicted, ok := reserve("192.0.2.1:1000")
	if !ok || evicted != held[0] {
		t.Fatalf("evicted %v, want the oldest connection of the equal holders", evicted)
	}
	for _, pending := range append(held, pending) {
		server.releaseHello(pending)
	}
	assertNoPendingHellos(t, server)

	server = NewNetServer(NetServerConfig{})
	server.maxPending = 3
	var attackers []*netPending
	for _, text := range []string{"[2001:db8:1::1]:1000", "[2001:db8:2::1]:1000", "[2001:db8:3::1]:1000"} {
		pending, _, ok := reserve(text)
		if !ok {
			t.Fatalf("%s was refused", text)
		}
		attackers = append(attackers, pending)
	}
	newcomer, evicted, ok := reserve("192.0.2.7:1000")
	if !ok || evicted != attackers[0] {
		t.Fatalf("member admitted=%v evicted %v, want the oldest attacker", ok, evicted)
	}
	next, evicted, ok := reserve("[2001:db8:1::2]:1000")
	if !ok || evicted == newcomer || evicted != attackers[1] {
		t.Fatalf("attacker newcomer admitted=%v evicted %v, want the oldest attacker, not the member", ok, evicted)
	}
	for _, pending := range append(attackers, newcomer, next) {
		server.releaseHello(pending)
	}
	assertNoPendingHellos(t, server)
}

func TestDirectNetEndsAtLeaseExpiryAndClosesMembers(t *testing.T) {
	h := startNet(t, netOptions{expiresIn: 800 * time.Millisecond})
	alice := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	if err := alice.SendDatagram(record(100, 8)); err != nil {
		t.Fatal(err)
	}
	receive(t, bob)
	outcome := h.outcome()
	details := netResult(t, outcome)
	if details.TerminalReason != contracts.RoomNetExpired || details.SourceToTarget.Packets != 1 || details.TargetToSource.Packets != 0 ||
		outcome.result.BytesProcessed != 100 || details.Targets[0].State != contracts.RoomNetTargetCompleted || details.Targets[0].Reason != nil {
		t.Fatalf("result = %+v (%d bytes)", details, outcome.result.BytesProcessed)
	}
	for _, conn := range []*quic.Conn{alice, bob} {
		if code := closeCode(t, conn); code != NetCloseEnded {
			t.Fatalf("close code = %d", code)
		}
	}

	conn, _, err := dialNet(t, h.runtime, netHello{Token: h.token("alice")})
	if err == nil {
		t.Fatal("an ended relay admitted a member")
	}
	if code := closeCode(t, conn); code != NetCloseUnauthorized {
		t.Fatalf("close code = %d", code)
	}
}

func TestDirectNetEndsOnceNoMemberIsConnectedForTheHeartbeatTimeout(t *testing.T) {
	h := startNet(t, netOptions{tune: func(handler *DirectNetHandler) { handler.heartbeatTimeout = 300 * time.Millisecond }})
	alice := joinNet(t, h, "alice")
	bob := joinNet(t, h, "bob")
	_ = bob.CloseWithError(0, "leaving")
	h.waitCounters(func(details contracts.NetProgressDetails) bool {
		return netTargetState(details) == contracts.RoomNetTargetJoining
	})

	time.Sleep(500 * time.Millisecond)
	select {
	case outcome := <-h.done:
		t.Fatalf("relay ended while a member was connected: %+v", outcome)
	default:
	}
	_ = alice.CloseWithError(0, "leaving")
	details := netResult(t, h.outcome())
	if details.TerminalReason != contracts.RoomNetEnded {
		t.Fatalf("terminal reason = %s", details.TerminalReason)
	}
	if target := details.Targets[0]; target.TargetMemberID != "bob" || target.State != contracts.RoomNetTargetCompleted || target.Reason != nil {
		t.Fatalf("target = %+v", target)
	}
}

func TestDirectNetEndsWhenNoMemberConnects(t *testing.T) {
	h := startNet(t, netOptions{tune: func(handler *DirectNetHandler) { handler.heartbeatTimeout = 200 * time.Millisecond }})
	details := netResult(t, h.outcome())
	if details.TerminalReason != contracts.RoomNetEnded {
		t.Fatalf("terminal reason = %s", details.TerminalReason)
	}
	target := details.Targets[0]
	if target.State != contracts.RoomNetTargetDropped || target.Reason == nil || *target.Reason != contracts.RoomNetReasonTargetJoinTimeout {
		t.Fatalf("a target that never joined = %+v", target)
	}
}

func TestDirectNetCancelledAssignmentClosesMembers(t *testing.T) {
	h := startNet(t, netOptions{})
	alice := joinNet(t, h, "alice")
	h.cancel()
	if outcome := h.outcome(); !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("outcome = %+v", outcome)
	}
	if code := closeCode(t, alice); code != NetCloseEnded {
		t.Fatalf("close code = %d", code)
	}
}

func TestDirectNetValidatesThePair(t *testing.T) {
	handler := NewDirectNetHandler(NewNetServer(NetServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseAddress: "127.0.0.1:{port}"}))
	expires := time.Now().UTC().Add(time.Hour)
	if err := handler.Validate(netSpec("net-1", "alice", []string{"bob"}, validNetDetails(), expires)); err != nil {
		t.Fatalf("a valid pair was refused: %v", err)
	}
	cases := map[string]domain.Spec{
		"two targets": netSpec("net-1", "alice", []string{"bob", "carol"}, validNetDetails(), expires),
		"self":        netSpec("net-1", "alice", []string{"alice"}, validNetDetails(), expires),
		"protocol":    netSpec("net-1", "alice", []string{"bob"}, withNetDetails(func(d *contracts.NetUnitDetails) { d.Protocol = "raw" }), expires),
		"heartbeat":   netSpec("net-1", "alice", []string{"bob"}, withNetDetails(func(d *contracts.NetUnitDetails) { d.HeartbeatTimeoutMS = 1 }), expires),
		"session":     netSpec("net-1", "alice", []string{"bob"}, withNetDetails(func(d *contracts.NetUnitDetails) { d.SessionID = "" }), expires),
		"long lease":  netSpec("net-1", "alice", []string{"bob"}, validNetDetails(), time.Now().Add(3*time.Hour)),
		"region":      netSpec("net-1", "alice", []string{"bob"}, withNetDetails(func(d *contracts.NetUnitDetails) { d.MemberRegions = []string{"mars"} }), expires),
	}
	for name, spec := range cases {
		if err := handler.Validate(spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	unconfigured := NewDirectNetHandler(NewNetServer(NetServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseAddress: "0.0.0.0:{port}"}))
	if err := unconfigured.Validate(netSpec("net-1", "alice", []string{"bob"}, validNetDetails(), expires)); err == nil {
		t.Error("an unspecified advertise address was accepted")
	}
}
