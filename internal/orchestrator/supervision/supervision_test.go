package supervision

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type fakePlane struct {
	routes       []session.Route
	capabilities map[session.ControlFamily][]string
}

func (p *fakePlane) Routes() []session.Route                      { return p.routes }
func (p *fakePlane) Handle(context.Context, string, []byte) error { return nil }
func (p *fakePlane) Capabilities(family session.ControlFamily) []string {
	return p.capabilities[family]
}
func (p *fakePlane) Open(context.Context, *session.Control) (stop func()) { return func() {} }

type fixture struct {
	connector               *session.BeamCoreConnector
	transfers, rooms, media *fakePlane
	runs                    *fakePlane
	planes                  *Planes
	mediaStarts, mediaStops atomic.Int32
	mediaStartErr           atomic.Pointer[error]
	runsIdle                atomic.Bool

	withdrawing atomic.Pointer[func()]
	mu          sync.Mutex
	available   []bool
}

func newFixture(t *testing.T, config planes.Config) *fixture {
	t.Helper()
	f := &fixture{
		transfers: &fakePlane{routes: []session.Route{
			{Type: "task_offer_batch", Family: session.FamilyTransfers, Offer: true},
			{Type: contracts.StorageProbeRelayOpenType, Family: session.FamilyStorageProbeRelay, Offer: true, Relay: true}},
			capabilities: map[session.ControlFamily][]string{session.FamilyTransfers: {contracts.TransferMultipartCapability},
				session.FamilyStorageProbeRelay: {contracts.StorageProbeRelayCapability}}},
		rooms: &fakePlane{routes: []session.Route{
			{Type: "room_task_offer_batch", Family: session.FamilyRoomTransfers, Offer: true},
			{Type: contracts.RoomWorkloadOffer, Family: session.FamilyRoomWorkloads, Offer: true, Queued: true}},
			capabilities: map[session.ControlFamily][]string{session.FamilyRoomTransfers: {contracts.RoomTransferCapability},
				session.FamilyRoomWorkloads: {string(domain.KindRoomMessage)}}},
		media: &fakePlane{routes: []session.Route{{Type: contracts.RoomWorkloadOffer, Family: session.FamilyMedia,
			Kinds: []domain.Kind{domain.KindRoomMedia}, Offer: true, Queued: true}},
			capabilities: map[session.ControlFamily][]string{session.FamilyMedia: {string(domain.KindRoomMedia)}}},
		runs: &fakePlane{routes: []session.Route{{Type: contracts.RoomWorkloadOffer, Family: session.FamilyRunExchange,
			Kinds: []domain.Kind{"action.exchange"}, Offer: true}}},
	}
	connector, err := session.NewBeamCoreConnector(session.NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1",
		GatewayURL: "https://orchestrator.test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, plane := range []session.Plane{f.transfers, f.rooms, f.media, f.runs} {
		connector.AttachPlane(plane)
	}
	f.connector = connector
	if config.MinBackoff == 0 {
		config.MinBackoff, config.MaxBackoff = 10*time.Millisecond, 20*time.Millisecond
	}
	config.Logf = t.Logf
	supervised, err := New(Config{Families: connector, Supervisor: config, IdlePoll: 5 * time.Millisecond},
		Unit{Name: "transfers", Planes: []session.Plane{f.transfers}},
		Unit{Name: "rooms", Planes: []session.Plane{f.rooms}},
		Unit{Name: "media", Planes: []session.Plane{f.media},
			Start: func() error {
				f.mediaStarts.Add(1)
				if err := f.mediaStartErr.Swap(nil); err != nil {
					return *err
				}
				return nil
			},
			Stop: func() { f.mediaStops.Add(1) }},
		Unit{Name: "runs", Planes: []session.Plane{f.runs},
			Available: func(available bool) {
				f.mu.Lock()
				f.available = append(f.available, available)
				f.mu.Unlock()
				if !available {
					if hook := f.withdrawing.Swap(nil); hook != nil {
						(*hook)()
					}
				}
			},
			Features:     func() []string { return []string{"run.seat", "run.streams"} },
			Idle:         f.runsIdle.Load,
			KeepAttached: []session.ControlFamily{session.FamilyRunExchange}})
	if err != nil {
		t.Fatal(err)
	}
	f.planes = supervised
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		supervised.Stop()
	})
	if err := supervised.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"transfers", "rooms", "media", "runs"} {
		f.awaitState(t, name, planes.StateReady)
	}
	return f
}

func (f *fixture) awaitState(t *testing.T, name string, state planes.State) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _ := f.planes.Status(name)
		if status.State == state {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plane %s is %s (%s), want %s", name, status.State, status.Reason, state)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *fixture) awaitStatus(t *testing.T, name string, ok func(Status) bool) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _ := f.planes.Status(name)
		if ok(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plane %s: %+v", name, status)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *fixture) attached() []session.ControlFamily {
	var attached []session.ControlFamily
	for _, status := range f.connector.Families() {
		if status.Attached {
			attached = append(attached, status.Family)
		}
	}
	return attached
}

func (f *fixture) lastAvailable() (bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.available) == 0 {
		return false, 0
	}
	return f.available[len(f.available)-1], len(f.available)
}

var everyFamily = []session.ControlFamily{session.FamilyTransfers, session.FamilyRoomTransfers, session.FamilyRoomWorkloads,
	session.FamilyMedia, session.FamilyRunExchange, session.FamilyStorageProbeRelay}

func without(families []session.ControlFamily, dropped ...session.ControlFamily) []session.ControlFamily {
	return slices.DeleteFunc(slices.Clone(families), func(family session.ControlFamily) bool { return slices.Contains(dropped, family) })
}

func TestEveryPlaneStartsReadyAndAdvertised(t *testing.T) {
	f := newFixture(t, planes.Config{})
	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached families %v, want every family %v", got, everyFamily)
	}
	if available, calls := f.lastAvailable(); !available || calls != 1 {
		t.Fatalf("runs availability %t after %d calls, want opened once", available, calls)
	}
	if f.mediaStarts.Load() != 1 || f.mediaStops.Load() != 0 {
		t.Fatalf("media started %d and stopped %d times, want started once", f.mediaStarts.Load(), f.mediaStops.Load())
	}
	want := map[string]struct {
		families     []session.ControlFamily
		capabilities []string
	}{
		"transfers": {[]session.ControlFamily{session.FamilyTransfers, session.FamilyStorageProbeRelay},
			[]string{contracts.StorageProbeRelayCapability, contracts.TransferMultipartCapability}},
		"rooms": {[]session.ControlFamily{session.FamilyRoomTransfers, session.FamilyRoomWorkloads},
			[]string{string(domain.KindRoomMessage), contracts.RoomTransferCapability}},
		"media": {[]session.ControlFamily{session.FamilyMedia}, []string{string(domain.KindRoomMedia)}},
		"runs":  {nil, []string{"run.seat", "run.streams"}},
	}
	snapshot := f.planes.Snapshot()
	if len(snapshot) != 4 {
		t.Fatalf("snapshot %+v", snapshot)
	}
	for _, status := range snapshot {
		expected := want[status.Name]
		if !status.Advertised || !slices.Equal(status.Families, expected.families) || !slices.Equal(status.Capabilities, expected.capabilities) ||
			(status.Name == "runs") != slices.Equal(status.KeptFamilies, []session.ControlFamily{session.FamilyRunExchange}) {
			t.Fatalf("plane %s: %+v, want families %v and capabilities %v advertised", status.Name, status, expected.families,
				expected.capabilities)
		}
	}
}

func TestACrashedPlaneWithdrawsOnlyItsOwnUntilItRestarts(t *testing.T) {
	f := newFixture(t, planes.Config{MinBackoff: 300 * time.Millisecond, MaxBackoff: time.Second, QuarantineCrashes: 5})
	if !f.planes.Fail("media", errors.New("media broke")) {
		t.Fatal("a running plane refused its failure")
	}
	status := f.awaitState(t, "media", planes.StateCrashed)
	if status.Advertised || status.LastError != "media broke" || status.Crashes != 1 {
		t.Fatalf("crashed media: %+v", status)
	}
	if got := f.attached(); !slices.Equal(got, without(everyFamily, session.FamilyMedia)) {
		t.Fatalf("attached while media crashed: %v", got)
	}
	if f.mediaStops.Load() != 1 {
		t.Fatalf("media stopped %d times, want once (its capacity report loses its roles)", f.mediaStops.Load())
	}
	if available, calls := f.lastAvailable(); !available || calls != 1 {
		t.Fatal("a media crash touched the runs plane")
	}
	status = f.awaitState(t, "media", planes.StateReady)
	if status.Restarts != 1 || f.mediaStarts.Load() != 2 {
		t.Fatalf("restarted media: %+v, %d starts", status, f.mediaStarts.Load())
	}
	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached after the restart: %v", got)
	}

	startErr := errors.New("drain file unreadable")
	f.mediaStartErr.Store(&startErr)
	f.planes.Fail("media", errors.New("media broke again"))
	f.awaitState(t, "media", planes.StateCrashed)
	f.awaitState(t, "media", planes.StateReady)
	if status, _ := f.planes.Status("media"); status.Crashes != 3 {
		t.Fatalf("crashes %d, want 3 (two panics and a failed start)", status.Crashes)
	}
}

func TestDisabledPlaneIsWithdrawnAndEnableRestoresIt(t *testing.T) {
	f := newFixture(t, planes.Config{})
	status, err := f.planes.Act(context.Background(), "runs", ActionDisable)
	if err != nil || status.State != planes.StateDisabled || status.Advertised {
		t.Fatalf("disable: %+v, %v", status, err)
	}
	if available, _ := f.lastAvailable(); available {
		t.Fatal("a disabled runs plane still takes seat offers")
	}

	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached while runs is disabled: %v", got)
	}
	if f.planes.Fail("runs", errors.New("late")) {
		t.Fatal("a disabled plane took a failure")
	}
	status, err = f.planes.Act(context.Background(), "runs", ActionEnable)
	if err != nil {
		t.Fatal(err)
	}
	f.awaitState(t, "runs", planes.StateReady)
	if available, _ := f.lastAvailable(); !available {
		t.Fatal("an enabled runs plane does not take seat offers")
	}
	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached after enable: %v", got)
	}
	if _, err := f.planes.Act(context.Background(), "nope", ActionEnable); !errors.Is(err, ErrUnknownPlane) {
		t.Fatalf("unknown plane: %v", err)
	}
	if _, err := f.planes.Act(context.Background(), "runs", "restart"); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action: %v", err)
	}
}

func TestDrainWithdrawsThenDisablesOnceIdle(t *testing.T) {
	f := newFixture(t, planes.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	status, err := f.planes.Act(ctx, "runs", ActionDrain)
	if err != nil || status.State != planes.StateDraining {
		t.Fatalf("drain of a busy plane: %+v, %v", status, err)
	}
	if available, _ := f.lastAvailable(); available {
		t.Fatal("a draining runs plane still takes seat offers")
	}
	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached while runs drains: %v", got)
	}
	f.runsIdle.Store(true)
	status = f.awaitState(t, "runs", planes.StateDisabled)
	if status.Reason != planes.ReasonDrained {
		t.Fatalf("drained plane: %+v", status)
	}
}

func TestDrainOfACrashedPlaneNeverRestoresIt(t *testing.T) {
	f := newFixture(t, planes.Config{MinBackoff: 300 * time.Millisecond, MaxBackoff: time.Second, QuarantineCrashes: 5})
	if !f.planes.Fail("media", errors.New("media broke")) {
		t.Fatal("a running plane refused its failure")
	}
	f.awaitState(t, "media", planes.StateCrashed)
	starts := f.mediaStarts.Load()
	status, err := f.planes.Act(context.Background(), "media", ActionDrain)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != planes.StateDisabled {
		status = f.awaitState(t, "media", planes.StateDisabled)
	}
	if status.Reason != planes.ReasonDrained || status.Advertised {
		t.Fatalf("a drained crashed plane: %+v", status)
	}
	time.Sleep(500 * time.Millisecond)
	if got := f.mediaStarts.Load(); got != starts {
		t.Fatalf("media started %d more times to drain", got-starts)
	}
	if got := f.attached(); slices.Contains(got, session.FamilyMedia) {
		t.Fatalf("the drained crashed plane attached its family again: %v", got)
	}
	if status, _ := f.planes.Status("media"); status.State != planes.StateDisabled {
		t.Fatalf("media after the backoff: %+v", status)
	}
}

func TestRepeatedCrashesQuarantineAPlane(t *testing.T) {
	f := newFixture(t, planes.Config{QuarantineCrashes: 2})
	f.planes.Fail("transfers", errors.New("one"))
	f.awaitStatus(t, "transfers", func(status Status) bool { return status.State == planes.StateReady && status.Restarts == 1 })
	f.planes.Fail("transfers", errors.New("two"))
	f.awaitState(t, "transfers", planes.StateQuarantined)
	if got := f.attached(); !slices.Equal(got, without(everyFamily, session.FamilyTransfers, session.FamilyStorageProbeRelay)) {
		t.Fatalf("attached while transfers is quarantined: %v", got)
	}
	if _, err := f.planes.Act(context.Background(), "transfers", ActionEnable); err != nil {
		t.Fatal(err)
	}
	if status := f.awaitState(t, "transfers", planes.StateReady); status.Crashes != 0 {
		t.Fatalf("released plane: %+v, want its crashes cleared", status)
	}
	if got := f.attached(); !slices.Equal(got, everyFamily) {
		t.Fatalf("attached after the release: %v", got)
	}
}

func TestAPlanePanicCrashesItsPlane(t *testing.T) {
	f := newFixture(t, planes.Config{MinBackoff: 300 * time.Millisecond, MaxBackoff: time.Second})
	f.planes.PlanePanic(&session.PlanePanic{Plane: f.rooms, MessageType: "room_task_offer_batch", Value: "boom"})
	status := f.awaitState(t, "rooms", planes.StateCrashed)
	if status.LastError == "" {
		t.Fatalf("crashed rooms: %+v", status)
	}
	if got := f.attached(); !slices.Equal(got, without(everyFamily, session.FamilyRoomTransfers, session.FamilyRoomWorkloads)) {
		t.Fatalf("attached while rooms crashed: %v", got)
	}
	f.awaitState(t, "rooms", planes.StateReady)

	f.planes.PlanePanic(&session.PlanePanic{Plane: &fakePlane{}, MessageType: "x", Value: "boom"})
	for _, status := range f.planes.Snapshot() {
		if status.State != planes.StateReady {
			t.Fatalf("plane %s is %s after an unknown plane's panic", status.Name, status.State)
		}
	}
}

func TestFailRefusedWhileThePlaneStops(t *testing.T) {
	f := newFixture(t, planes.Config{})

	failAtWithdrawal := func() (accepted func() bool) {
		taken := make(chan bool, 1)
		hook := func() { taken <- f.planes.Fail("runs", errors.New("panicked while stopping")) }
		f.withdrawing.Store(&hook)
		return func() bool {
			select {
			case accepted := <-taken:
				return accepted
			case <-time.After(5 * time.Second):
				t.Fatal("the plane was not withdrawn")
				return false
			}
		}
	}
	accepted := failAtWithdrawal()
	if _, err := f.planes.Act(context.Background(), "runs", ActionDisable); err != nil {
		t.Fatal(err)
	}
	if accepted() {
		t.Fatal("a failure while the plane is disabled was accepted")
	}
	if status := f.awaitState(t, "runs", planes.StateDisabled); status.LastError != "" {
		t.Fatalf("disabled plane: %+v", status)
	}

	if _, err := f.planes.Act(context.Background(), "runs", ActionEnable); err != nil {
		t.Fatal(err)
	}
	f.awaitState(t, "runs", planes.StateReady)
	accepted = failAtWithdrawal()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if status, err := f.planes.Act(ctx, "runs", ActionDrain); err != nil || status.State != planes.StateDraining {
		t.Fatalf("drain of a busy plane: %+v, %v", status, err)
	}
	if accepted() {
		t.Fatal("a failure as the plane is drained was accepted")
	}
	if f.planes.Fail("runs", errors.New("panicked while draining")) {
		t.Fatal("a draining plane took a failure")
	}
	f.runsIdle.Store(true)
	if status := f.awaitState(t, "runs", planes.StateDisabled); status.Reason != planes.ReasonDrained || status.LastError != "" {
		t.Fatalf("drained plane: %+v", status)
	}
}
