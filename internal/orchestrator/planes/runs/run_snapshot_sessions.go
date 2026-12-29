package runs

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type storedSession struct {
	WorkloadID  string               `json:"workload_id"`
	Offer       exchangeSessionOffer `json:"offer"`
	Pending     bool                 `json:"pending,omitempty"`
	Closing     bool                 `json:"closing,omitempty"`
	WorkerIDs   []string             `json:"worker_ids"`
	Receipts    []runseat.Receipt    `json:"receipts,omitempty"`
	ReceiptBase int64                `json:"receipt_base,omitempty"`
	ProgressSeq int64                `json:"progress_seq,omitempty"`
	Files       int64                `json:"files,omitempty"`
	Bytes       int64                `json:"bytes,omitempty"`
}

type storedExchange struct {
	RunID        string   `json:"run_id"`
	CircuitID    string   `json:"circuit_id"`
	Token        string   `json:"token,omitempty"`
	Peers        []string `json:"peers,omitempty"`
	Version      uint64   `json:"version"`
	Cross        uint64   `json:"cross,omitempty"`
	CrossLinks   bool     `json:"cross_links,omitempty"`
	LinksVersion uint64   `json:"links_version,omitempty"`
}

type storedRoute struct {
	RunID    string            `json:"run_id"`
	RelayID  string            `json:"relay_id"`
	Seats    [2]string         `json:"seats"`
	Attempts map[string]string `json:"attempts"`
	URL      string            `json:"url"`
	Cert     string            `json:"cert"`
	Expires  string            `json:"expires"`
	Tokens   map[string]string `json:"tokens"`
}

type storedPart struct {
	WorkerID    string                  `json:"worker_id"`
	NodeID      string                  `json:"node_id,omitempty"`
	Seats       []runseat.WorkspaceSeat `json:"seats"`
	Lanes       []runseat.WorkspaceLane `json:"lanes,omitempty"`
	WorkloadKey string                  `json:"workload_key,omitempty"`
	Dispatched  bool                    `json:"dispatched,omitempty"`
	Done        bool                    `json:"done,omitempty"`
}

type storedLeg struct {
	Offer          workspaceLegOffer               `json:"offer"`
	WorkerIDs      []string                        `json:"worker_ids"`
	Parts          []storedPart                    `json:"parts"`
	Artifact       *runcontrol.ArtifactDigest      `json:"artifact,omitempty"`
	RuntimeSent    map[string]bool                 `json:"runtime_sent,omitempty"`
	HeldSent       bool                            `json:"held_sent,omitempty"`
	Relayed        map[string]int                  `json:"relayed,omitempty"`
	StorageRelayed map[string]int                  `json:"storage_relayed,omitempty"`
	ProgressSeq    int64                           `json:"progress_seq,omitempty"`
	Files          int64                           `json:"files,omitempty"`
	Bytes          int64                           `json:"bytes,omitempty"`
	Failures       []contracts.RoomWorkloadFailure `json:"failures,omitempty"`
}

func (r *RunConnector) snapshotSessionsLocked(store *runPlaneStore, state *runPlaneState, marks writtenMarks) {
	for _, workloadID := range slices.Sorted(maps.Keys(r.sessions)) {
		session := r.sessions[workloadID]
		state.Sessions = append(state.Sessions, storedSession{WorkloadID: workloadID, Offer: session.offer, Pending: session.pending,
			Closing: session.closing, WorkerIDs: slices.Clone(session.workerIDs), Receipts: slices.Clone(session.receipts),
			ReceiptBase: session.receiptBase, ProgressSeq: session.progressSeq, Files: session.files, Bytes: session.bytes})
		marks.receipts[session] = session.receiptBase + int64(len(session.receipts))
	}
	for _, runID := range slices.Sorted(maps.Keys(r.exchange)) {
		exchange := r.exchange[runID]
		state.Exchanges = append(state.Exchanges, storedExchange{RunID: runID, CircuitID: exchange.circuitID, Token: exchange.token,
			Peers: slices.Clone(exchange.peers), Version: exchange.version, Cross: exchange.cross, CrossLinks: exchange.crossLinks,
			LinksVersion: exchange.linksVersion})
	}
	for runID, workers := range r.readDirect {
		if state.ReadDirect == nil {
			state.ReadDirect = map[string][]string{}
		}
		state.ReadDirect[runID] = slices.Sorted(maps.Keys(workers))
	}
	for _, runID := range slices.Sorted(maps.Keys(r.relayRoutes)) {
		routes := r.relayRoutes[runID]
		pairs := slices.SortedFunc(maps.Keys(routes), func(a, b [2]string) int {
			return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
		})
		for _, pair := range pairs {
			route := routes[pair]
			state.Routes = append(state.Routes, storedRoute{RunID: runID, RelayID: route.relayID, Seats: route.seats,
				Attempts: maps.Clone(route.attempts), URL: route.url, Cert: route.cert, Expires: route.expires, Tokens: maps.Clone(route.tokens)})
		}
	}
	legs := map[string]storedLeg{}
	for _, workloadID := range slices.Sorted(maps.Keys(r.workspaces)) {
		leg := r.workspaces[workloadID]
		stored, ok := r.storedLegLocked(leg)
		if !ok {

			if stored, ok = store.legs[workloadID]; !ok || stored.Offer.Attempt != leg.offer.Attempt {
				continue
			}
		}
		legs[workloadID] = stored
		state.Legs = append(state.Legs, stored)
	}
	store.legs = legs
}

func (r *RunConnector) storedLegLocked(leg *runWorkspaceLeg) (storedLeg, bool) {
	if !leg.sending.TryLock() {
		return storedLeg{}, false
	}
	defer leg.sending.Unlock()
	if leg.ended {
		return storedLeg{}, false
	}
	stored := storedLeg{Offer: leg.offer, WorkerIDs: slices.Clone(leg.workerIDs), Artifact: leg.artifact, RuntimeSent: maps.Clone(leg.runtimeSent),
		HeldSent: leg.heldSent, Relayed: maps.Clone(leg.relayed), StorageRelayed: maps.Clone(leg.storageRelayed), ProgressSeq: leg.progressSeq,
		Files: leg.files, Bytes: leg.bytes, Failures: slices.Clone(leg.failures)}
	for _, workerID := range slices.Sorted(maps.Keys(leg.parts)) {
		part := leg.parts[workerID]
		stored.Parts = append(stored.Parts, storedPart{WorkerID: part.workerID, NodeID: part.nodeID, Seats: slices.Clone(part.seats),
			Lanes: slices.Clone(part.lanes), WorkloadKey: part.workloadKey, Dispatched: part.dispatched, Done: part.done})
	}
	return stored, true
}

func (r *RunConnector) restoreSessionsLocked(state runPlaneState) {
	for _, stored := range state.Sessions {
		r.sessions[stored.WorkloadID] = &exchangeSession{offer: stored.Offer, pending: stored.Pending, closing: stored.Closing,
			workerIDs: stored.WorkerIDs, receipts: stored.Receipts, receiptBase: stored.ReceiptBase,
			persistedThrough: stored.ReceiptBase + int64(len(stored.Receipts)), progressSeq: stored.ProgressSeq, files: stored.Files,
			bytes: stored.Bytes}
	}
	for _, stored := range state.Exchanges {
		r.exchange[stored.RunID] = &runExchange{circuitID: stored.CircuitID, token: stored.Token, peers: stored.Peers, version: stored.Version,
			cross: stored.Cross, crossLinks: stored.CrossLinks, linksVersion: stored.LinksVersion}
	}
	for runID, workers := range state.ReadDirect {
		r.readDirect[runID] = map[string]bool{}
		for _, workerID := range workers {
			r.readDirect[runID][workerID] = true
		}
	}
	for _, stored := range state.Routes {
		if r.relayRoutes[stored.RunID] == nil {
			r.relayRoutes[stored.RunID] = map[[2]string]*relayRoute{}
		}
		r.relayRoutes[stored.RunID][stored.Seats] = &relayRoute{relayID: stored.RelayID, seats: stored.Seats, attempts: stored.Attempts,
			url: stored.URL, cert: stored.Cert, expires: stored.Expires, tokens: stored.Tokens}
	}
	for _, stored := range state.Legs {
		leg := &runWorkspaceLeg{offer: stored.Offer, workerIDs: stored.WorkerIDs, parts: map[string]*runWorkspacePart{},
			artifact: stored.Artifact, runtimeSent: orEmpty(stored.RuntimeSent), heldSent: stored.HeldSent, relayed: orEmpty(stored.Relayed),
			storageRelayed: orEmpty(stored.StorageRelayed), progressSeq: stored.ProgressSeq, files: stored.Files, bytes: stored.Bytes,
			failures: stored.Failures}
		for _, part := range stored.Parts {
			leg.parts[part.WorkerID] = &runWorkspacePart{workerID: part.WorkerID, nodeID: part.NodeID, seats: part.Seats, lanes: part.Lanes,
				workloadKey: part.WorkloadKey, dispatched: part.Dispatched, done: part.Done}
		}
		r.workspaces[stored.Offer.WorkloadID] = leg
		if r.store != nil {
			r.store.legs[stored.Offer.WorkloadID] = stored
		}
	}
}

func orEmpty[V any](values map[string]V) map[string]V {
	if values == nil {
		return map[string]V{}
	}
	return values
}
