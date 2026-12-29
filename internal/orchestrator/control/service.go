package control

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

const ProtocolVersion = 1

type WorkerHello struct {
	Identity               workload.Identity
	OrchestratorDelegation []byte
	SoftwareVersion        string
	ProtocolVersion        uint32
	Capabilities           []string
	CapabilityManifest     *contracts.CapabilityManifest
	TotalResources         workload.Resources
	LastPlanVersion        uint64
	LastEventCursor        uint64
}

type OrchestratorWelcome struct {
	OrchestratorID     string
	OrchestratorHotkey string
	SessionID          string
	HeartbeatInterval  time.Duration
	ConfigEpoch        uint64
	CurrentPlanVersion uint64
}

type Service struct {
	orchestratorID    string
	registry          *registry.Registry
	heartbeatInterval time.Duration
	configEpoch       uint64
	now               func() time.Time
}

func NewService(orchestratorID string, registry *registry.Registry, configEpoch uint64) (*Service, error) {
	if orchestratorID == "" || registry == nil || configEpoch == 0 {
		return nil, errors.New("orchestrator_id, registry, and positive config epoch are required")
	}
	return &Service{orchestratorID: orchestratorID, registry: registry, heartbeatInterval: 10 * time.Second, configEpoch: configEpoch, now: time.Now}, nil
}

func (s *Service) Accept(hello WorkerHello) (OrchestratorWelcome, error) {
	if hello.ProtocolVersion != ProtocolVersion {
		return OrchestratorWelcome{}, errors.New("unsupported Worker control protocol version")
	}
	if err := hello.Identity.Validate(); err != nil {
		return OrchestratorWelcome{}, err
	}
	if hello.Identity.OrchestratorID != s.orchestratorID {
		return OrchestratorWelcome{}, errors.New("Worker identity belongs to another Orchestrator")
	}
	membership, exists := s.registry.Membership(hello.Identity.WorkerID)
	if !exists || membership.Status != "active" {
		return OrchestratorWelcome{}, errors.New("worker is not an active member of this Orchestrator")
	}
	if err := membership.Validate(s.now()); err != nil {
		return OrchestratorWelcome{}, err
	}
	if membership.OrchestratorID != s.orchestratorID {
		return OrchestratorWelcome{}, errors.New("worker belongs to another Orchestrator")
	}
	if membership.NodeID != "" && membership.NodeID != hello.Identity.NodeID {
		return OrchestratorWelcome{}, errors.New("worker node identity does not match its membership")
	}
	observation, exists := s.registry.Observation(hello.Identity.WorkerID)
	if exists && observation.NodeID != "" && observation.NodeID != hello.Identity.NodeID {
		return OrchestratorWelcome{}, errors.New("worker node identity changed without membership update")
	}
	currentPlanVersion := hello.LastPlanVersion
	if exists && observation.PlanVersion > currentPlanVersion {
		currentPlanVersion = observation.PlanVersion
	}
	if _, err := workerCapabilities(hello.Identity, hello.CapabilityManifest); err != nil {
		return OrchestratorWelcome{}, err
	}
	sessionBytes := make([]byte, 16)
	if _, err := rand.Read(sessionBytes); err != nil {
		return OrchestratorWelcome{}, err
	}
	return OrchestratorWelcome{
		OrchestratorID: s.orchestratorID, SessionID: "session_" + hex.EncodeToString(sessionBytes),
		HeartbeatInterval: s.heartbeatInterval, ConfigEpoch: s.configEpoch,
		CurrentPlanVersion: currentPlanVersion, OrchestratorHotkey: strings.TrimSpace(s.registry.Hotkey()),
	}, nil
}

type Measurements struct {
	Declared *workload.DeclaredCapacity
	Usage    *workload.Usage

	Media *mediacontracts.WorkerCapacity
}

func (s *Service) Heartbeat(identity workload.Identity, nodePublicKey ed25519.PublicKey, status, region, circuitEndpoint string,
	_ []string, capabilityManifest *contracts.CapabilityManifest,
	total, available workload.Resources, planVersion uint64, measured Measurements) error {
	canonicalCapabilities, err := workerCapabilities(identity, capabilityManifest)
	if err != nil {
		return err
	}
	if measured.Declared != nil && measured.Declared.Validate() != nil {
		measured.Declared = nil
	}
	if measured.Usage != nil && measured.Usage.Validate() != nil {
		measured.Usage = nil
	}
	if measured.Media != nil && (measured.Media.WorkerID != identity.WorkerID || contracts.ValidateWorkerMediaCapacity(*measured.Media) != nil) {
		measured.Media = nil
	}
	return s.registry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: identity.WorkerID, NodeID: identity.NodeID, NodePublicKey: nodePublicKey, Region: region,
		Status: status, Capabilities: canonicalCapabilities, Total: total, Available: available,
		ObservedAt: s.now(), PlanVersion: planVersion, CircuitEndpoint: circuitEndpoint,
		Declared: measured.Declared, Usage: measured.Usage, Media: measured.Media,
	}, s.now())
}

func workerCapabilities(identity workload.Identity, manifest *contracts.CapabilityManifest) ([]string, error) {
	if manifest == nil {
		return nil, nil
	}
	if manifest.SchemaVersion != contracts.RoomTransferSchemaVersion || manifest.ActorType != "worker" ||
		strings.TrimSpace(manifest.ActorID) != identity.WorkerID || strings.TrimSpace(manifest.SoftwareVersion) == "" ||
		manifest.ObservedAt.IsZero() {
		return nil, errors.New("invalid worker capability manifest")
	}
	supported := make([]string, 0, len(manifest.Capabilities))
	for _, capability := range contracts.NormalizeCapabilities(manifest.Capabilities) {
		if contracts.SupportsCapability(*manifest, capability) {
			supported = append(supported, capability)
		}
	}
	return supported, nil
}
