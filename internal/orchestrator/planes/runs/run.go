package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/reachability"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/nats-io/nats.go"
)

var (
	runKeyRefresh  = 24 * time.Hour
	runKeyValidity = 30 * 24 * time.Hour

	runRelayInterval = time.Second

	runSeatAssignment = 30 * 24 * time.Hour

	runStopMargin = 15 * time.Second

	runAckInterval = 2 * time.Second
)

type RunCircuits interface {
	UpsertCircuit(context.Context, circuit.Plan) error
	UpsertCrossCircuit(ctx context.Context, plan circuit.Plan, foreign []string) error
	RevokeCircuit(context.Context, circuit.Revocation) error
}

type RunConnector struct {
	config   session.NATSConfig
	policy   ActionPolicy
	tasks    *dispatch.Service
	registry *registry.Registry
	circuits RunCircuits
	key      ed25519.PrivateKey
	keyID    string

	mu      planeMutex
	conn    *nats.Conn
	waiters map[string]actionWaiter

	seats map[string]*runSeat

	outbox map[string][]*runEntry

	exchange map[string]*runExchange

	readDirect map[string]map[string]bool

	relayRoutes map[string]map[[2]string]*relayRoute

	relaysAccepted func() bool

	crossAccepted func() bool

	serveLinks map[string]*serveLink

	exchangeLocks [exchangeLockStripes]sync.Mutex

	serveRelayFailed map[string]map[string]time.Time

	sessions map[string]*exchangeSession

	workspaces map[string]*runWorkspaceLeg

	produced   map[string][]workspaceProduced
	deliveries map[string][]workspaceDelivery

	reporter RoomWorkloadReporter

	epochs map[string]int64

	reports map[string]*runReportBatch

	actionHeld func() map[string]bool

	laneRedeemer RunLaneRedeemer

	laneKeys map[string]map[string]ed25519.PublicKey

	receiptBatches map[string]*runReceiptBatch

	relays map[string]*runRelay

	capacityChanged func()

	sharedSeats func() bool

	reachability *reachability.Prober

	reachabilityAccepted func() bool

	capacity *capacityModel

	rejections map[string]rejectionNote

	withdrawn bool

	life  planeLife
	store *runPlaneStore

	flushing atomic.Bool

	requester func(ctx context.Context, messageType string, message any) (any, error)

	publisher func(messageType string, data []byte)

	entryQueued func()
}

type WorkerHold struct {
	Lanes bool

	Unstarted domain.Resources
}

type runExchange struct {
	circuitID, token string
	peers            []string
	version, cross   uint64

	crossLinks   bool
	linksVersion uint64
}

func NewRunConnector(config session.NATSConfig, policy ActionPolicy, tasks *dispatch.Service, orchestratorRegistry *registry.Registry,
	circuits RunCircuits, key ed25519.PrivateKey) (*RunConnector, error) {
	if tasks == nil || orchestratorRegistry == nil || circuits == nil || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("run connector needs the orchestration service, the Worker registry, WCP circuits and a run-log key")
	}
	if strings.TrimSpace(config.Hotkey) == "" {
		return nil, errors.New("run connector needs the orchestrator hotkey")
	}
	if config.Environment == "" {
		config.Environment = "dev"
	}
	trim := func(values []string) []string {
		trimmed := []string{}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" && !slices.Contains(trimmed, value) {
				trimmed = append(trimmed, value)
			}
		}
		return trimmed
	}
	policy.Runtimes, policy.TrustLevels = trim(policy.Runtimes), trim(policy.TrustLevels)
	sum := sha256.Sum256(key.Public().(ed25519.PublicKey))
	run := &RunConnector{config: config, policy: policy, tasks: tasks, registry: orchestratorRegistry, circuits: circuits,
		key: key, keyID: "rk_" + hex.EncodeToString(sum[:16]), waiters: map[string]actionWaiter{},
		seats: map[string]*runSeat{}, outbox: map[string][]*runEntry{}, exchange: map[string]*runExchange{}, readDirect: map[string]map[string]bool{}, relayRoutes: map[string]map[[2]string]*relayRoute{}, serveLinks: map[string]*serveLink{}, serveRelayFailed: map[string]map[string]time.Time{},
		sessions: map[string]*exchangeSession{}, workspaces: map[string]*runWorkspaceLeg{}, produced: map[string][]workspaceProduced{}, deliveries: map[string][]workspaceDelivery{}, epochs: map[string]int64{}, reports: map[string]*runReportBatch{},
		laneKeys: map[string]map[string]ed25519.PublicKey{}, receiptBatches: map[string]*runReceiptBatch{}, relays: map[string]*runRelay{},
		capacity: newCapacityModel()}

	run.mu.onPanic = func() { run.life.rebuild.Store(true) }
	return run, nil
}

func (r *RunConnector) serveLoop(ctx context.Context, conn *nats.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inbound := make(chan *nats.Msg, 256)
	subscription, err := conn.Subscribe(r.subject("runtime", "*"), func(message *nats.Msg) {
		r.receive(message, inbound)
	})
	if err != nil {
		log.Printf("run plane: subscribe: %v", err)
		return
	}
	defer subscription.Unsubscribe()
	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.conn == conn {
			r.conn = nil
		}
		r.mu.Unlock()
	}()
	r.tasks.RegisterSink(dispatch.SourceRun, r)
	defer r.tasks.RegisterSink(dispatch.SourceRun, nil)
	r.closeOrphans(ctx)
	r.goSafe("run_keys", func() { r.runKeys(ctx) })
	r.goSafe("heartbeat", func() { r.runHeartbeat(ctx) })
	r.goSafe("relay", func() { r.runRelay(ctx) })
	r.goSafe("serve_relays", func() { r.runServeRelays(ctx) })
	check := time.NewTicker(5 * time.Second)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-check.C:
			if conn.IsClosed() {
				return
			}
		case message := <-inbound:
			r.handleContained(ctx, message)
		}
	}
}

func (r *RunConnector) subject(direction, messageType string) string {
	return runcontrol.BuildSubject(r.config.Environment, direction, strings.TrimSpace(r.config.Hotkey), messageType)
}

func (r *RunConnector) receive(message *nats.Msg, inbound chan<- *nats.Msg) {
	defer r.contain("receive")
	messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
	if !strings.HasSuffix(messageType, "_ack") {
		select {
		case inbound <- message:
		default:
			log.Printf("drop run plane %s: queue full", messageType)
		}
		return
	}
	value, err := runcontrol.Decode(message.Subject, message.Data, runcontrol.DecodeOptions{Direction: "runtime"})
	if err != nil {
		log.Printf("ignore unreadable run plane %s: %v", messageType, err)
		return
	}
	encoded, _ := json.Marshal(value)
	var ack struct {
		AckedMessageID *string             `json:"acked_message_id"`
		Error          *runcontrol.Failure `json:"error"`
	}
	_ = json.Unmarshal(encoded, &ack)
	if ack.AckedMessageID == nil {
		log.Printf("run plane %s refused an unreadable message: %v", messageType, ack.Error)
		return
	}
	r.mu.Lock()
	waiter, ok := r.waiters[*ack.AckedMessageID]
	r.mu.Unlock()
	if ok && waiter.ackType == messageType {
		select {
		case waiter.acks <- value:
		default:
		}
	}
}

func (r *RunConnector) handleContained(ctx context.Context, message *nats.Msg) {
	defer r.contain(message.Subject[strings.LastIndex(message.Subject, ".")+1:])
	r.handle(ctx, message)
}

func (r *RunConnector) handle(ctx context.Context, message *nats.Msg) {
	messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
	value, err := runcontrol.Decode(message.Subject, message.Data, runcontrol.DecodeOptions{Direction: "runtime"})
	if err != nil {
		log.Printf("refuse run plane %s: %v", messageType, err)
		switch messageType {
		case "seat_start":
			r.publish("seat_ack", r.seatAck(nil, nil, nil, "invalid_payload", err.Error()))
		case "task_invoke":
			r.publish("task_ack", r.taskAck(nil, nil, nil, nil, "invalid_payload", err.Error()))
		}
		return
	}
	switch typed := value.(type) {
	case *runcontrol.SeatStart:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.TaskInvoke:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.SessionSignal:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.SeatStreams:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.CloneExport:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.CloneImport:
		r.observeEpoch(typed.RunID, typed.Epoch)
	case *runcontrol.AuditExport:
		r.observeEpoch(typed.RunID, typed.Epoch)
	}
	switch typed := value.(type) {
	case *runcontrol.SeatOffer:

		r.goSafe("seat_offer", func() { r.takeSeatOffer(ctx, typed) })
	case *runcontrol.RelayOffer:
		r.goSafe("relay_offer", func() { r.takeRelayOffer(ctx, typed) })
	case *runcontrol.RelayRelease:
		r.handleRelayRelease(ctx, typed)
	case *runcontrol.RelayRoute:
		r.publish("relay_route_ack", r.handleRelayRoute(ctx, typed))
	case *runcontrol.SeatStart:
		r.publish("seat_ack", r.handleSeatStart(ctx, typed))
	case *runcontrol.SeatStop:
		r.handleSeatStop(ctx, typed)
	case *runcontrol.TaskInvoke:
		r.publish("task_ack", r.handleTaskInvoke(ctx, typed))
	case *runcontrol.TaskCancel:
		r.handleTaskCancel(ctx, typed)
	case *runcontrol.TaskStop:
		r.handleTaskStop(ctx, typed)
	case *runcontrol.SessionSignal:
		r.handleSessionSignal(ctx, typed)
	case *runcontrol.SeatStreams:
		r.handleSeatStreams(ctx, typed)
	case *runcontrol.CloneExport:
		r.handleCloneExport(ctx, typed)
	case *runcontrol.CloneImport:
		r.handleCloneImport(ctx, typed)
	case *runcontrol.AuditExport:
		r.handleAuditExport(ctx, typed)
	case *runcontrol.TransferSource:

		log.Printf("ignore transfer_source %s for %s/%s: a Worker seat serves TR without it", typed.TransferID, typed.RunID, typed.SeatID)
	}
}

func (r *RunConnector) observeEpoch(runID string, epoch int64) {
	r.mu.Lock()
	newer := epoch > r.epochs[runID]
	if newer {
		r.epochs[runID] = epoch
	}
	r.mu.Unlock()
	if newer {
		r.resignStale(runID, epoch)
	}
}

func (r *RunConnector) HeldWorkers() (held map[string]WorkerHold) {
	defer r.contain("held_workers")
	r.mu.Lock()
	defer r.mu.Unlock()
	held = map[string]WorkerHold{}
	for _, seat := range r.seats {
		hold, seen := held[seat.workerID]
		hold.Lanes = (!seen || hold.Lanes) && seat.offerStreams != nil
		if seat.workloadKey == "" {
			hold.Unstarted = hold.Unstarted.Add(seatResources(seat.resources))
		}
		held[seat.workerID] = hold
	}
	return held
}

func (r *RunConnector) changed() {
	if r.capacityChanged != nil {
		r.capacityChanged()
	}
}

func (r *RunConnector) ownHotkey(hotkey string) bool {
	return strings.EqualFold(strings.TrimSpace(hotkey), strings.TrimSpace(r.config.Hotkey))
}
