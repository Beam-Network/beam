package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"

	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/vmihailenco/msgpack/v5"
)

type ControlFamily string

const (
	FamilyTransfers ControlFamily = "transfers"

	FamilyRoomTransfers ControlFamily = "room-transfers"

	FamilyRoomWorkloads ControlFamily = "room-workloads"

	FamilyMedia ControlFamily = "media"

	FamilyRunExchange ControlFamily = "run-exchange"

	FamilyStorageProbeRelay ControlFamily = "storage-probe-relay"
)

func ControlFamilies() []ControlFamily {
	return []ControlFamily{FamilyTransfers, FamilyRoomTransfers, FamilyRoomWorkloads, FamilyMedia, FamilyRunExchange,
		FamilyStorageProbeRelay}
}

type ControlFamilyStatus struct {
	Family ControlFamily

	Configured bool

	Attached bool
}

type controlFamilies struct {
	mu       sync.RWMutex
	detached map[ControlFamily]bool

	changes chan struct{}
}

func newControlFamilies() *controlFamilies {
	return &controlFamilies{detached: map[ControlFamily]bool{}, changes: make(chan struct{}, 1)}
}

func (f *controlFamilies) attached(family ControlFamily) bool {
	if f == nil {
		return true
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return !f.detached[family]
}

func (f *controlFamilies) set(family ControlFamily, attached bool) bool {
	f.mu.Lock()
	changed := f.detached[family] == attached
	if attached {
		delete(f.detached, family)
	} else {
		f.detached[family] = true
	}
	f.mu.Unlock()
	if changed {
		select {
		case f.changes <- struct{}{}:
		default:
		}
	}
	return changed
}

func (f *controlFamilies) changed() <-chan struct{} {
	if f == nil {
		return nil
	}
	return f.changes
}

type planeRoute struct {
	Route
	plane Plane
}

type controlRoutes struct {
	types  []string
	routes map[string][]planeRoute

	planes map[ControlFamily][]Plane

	queued bool
}

func newControlRoutes(planes []Plane) *controlRoutes {
	var all []planeRoute
	for _, plane := range planes {
		for _, route := range plane.Routes() {
			all = append(all, planeRoute{Route: route, plane: plane})
		}
	}

	order := map[ControlFamily]int{}
	for index, family := range ControlFamilies() {
		order[family] = index
	}
	slices.SortStableFunc(all, func(left, right planeRoute) int { return order[left.Family] - order[right.Family] })
	table := &controlRoutes{routes: map[string][]planeRoute{}, planes: map[ControlFamily][]Plane{}}
	for _, route := range all {
		if _, known := table.routes[route.Type]; !known {
			table.types = append(table.types, route.Type)
		}
		table.routes[route.Type] = append(table.routes[route.Type], route)
		table.queued = table.queued || route.Queued
	}
	for _, plane := range planes {
		for _, route := range plane.Routes() {
			if !slices.Contains(table.planes[route.Family], plane) {
				table.planes[route.Family] = append(table.planes[route.Family], plane)
			}
		}
	}
	return table
}

func (table *controlRoutes) route(messageType string, decode func() domain.Kind, queuedOnly bool) *planeRoute {
	routes := table.routes[messageType]
	var fallback *planeRoute
	kind, decoded := domain.Kind(""), false
	for index := range routes {
		route := &routes[index]
		if queuedOnly && !route.Queued {
			continue
		}
		if len(route.Kinds) == 0 {
			if fallback == nil {
				fallback = route
			}
			continue
		}
		if !decoded {
			kind, decoded = decode(), true
		}
		if route.takes(kind) {
			return route
		}
	}
	return fallback
}

func (table *controlRoutes) configured(family ControlFamily) bool {
	return table != nil && len(table.planes[family]) > 0
}

type controlRouter struct {
	control *Control
	table   *controlRoutes
	queue   *roomWorkloadQueue
	types   []string
}

func (control *Control) newRouter(queue *roomWorkloadQueue) *controlRouter {
	return &controlRouter{control: control, table: control.routes, queue: queue, types: control.routes.types}
}

func msgpackKind(encoded []byte) domain.Kind {
	var envelope struct {
		Kind domain.Kind `msgpack:"kind"`
	}
	_ = msgpack.Unmarshal(encoded, &envelope)
	return envelope.Kind
}

func (r *controlRouter) dispatch(ctx context.Context, messageType string, encoded []byte) error {
	if _, ok := r.table.routes[messageType]; !ok {
		return fmt.Errorf("unknown control message type %q", messageType)
	}
	route := r.table.route(messageType, func() domain.Kind { return msgpackKind(encoded) }, false)
	if route == nil {
		return errors.New("generic room workload service is missing")
	}
	if route.Offer && !r.control.families.attached(route.Family) {
		r.control.refuseDetached(route, messageType, encoded)
		return nil
	}
	if route.Queued {
		return r.enqueue(ctx, route.plane, encoded, messageType == "room_workload_cancel")
	}
	return handleRecovered(ctx, route.plane, messageType, encoded, r.control.onPanic)
}

func (r *controlRouter) enqueue(ctx context.Context, plane Plane, encoded []byte, cancel bool) error {
	if r.queue == nil {
		return errors.New("generic room workload service is missing")
	}
	messageType := "room_workload_offer"
	if cancel {
		messageType = "room_workload_cancel"
	}
	payload, err := DecodePayload(encoded, messageType)
	if err != nil {
		return err
	}
	var identity struct {
		WorkloadID string `json:"workload_id"`
	}
	if err := json.Unmarshal(payload, &identity); err != nil {
		return err
	}
	if identity.WorkloadID == "" {
		return errors.New("room workload id is required")
	}
	return r.queue.enqueue(ctx, roomWorkloadJob{workloadID: identity.WorkloadID, payload: payload, cancel: cancel, plane: plane})
}

func (control *Control) processRoomWorkloadJob(ctx context.Context, job roomWorkloadJob) error {
	messageType := "room_workload_offer"
	if job.cancel {
		messageType = "room_workload_cancel"
	}
	return handleRecovered(ctx, job.plane, messageType, job.payload, control.onPanic)
}

func (r *controlRouter) hasRelays() bool {
	for _, messageType := range r.types {
		if r.relayType(messageType) {
			return true
		}
	}
	return false
}

func (r *controlRouter) relayType(messageType string) bool {
	routes := r.table.routes[messageType]
	return len(routes) > 0 && routes[0].Relay
}

func (control *Control) refuseDetached(route *planeRoute, messageType string, encoded []byte) {
	if route.Refuse != nil {
		route.Refuse(encoded)
	}
	log.Printf("BeamCore %s not taken: the %s family is detached", messageType, route.Family)
}

func checkFamily(family ControlFamily) error {
	if slices.Contains(ControlFamilies(), family) {
		return nil
	}
	return fmt.Errorf("unknown control family %q (one of %v)", family, ControlFamilies())
}
