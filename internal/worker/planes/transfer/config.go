package transfer

import (
	"errors"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
)

const PlaneName = "transfer"

type Config struct {
	Multipart    bool `json:"multipart,omitempty"`
	SourceDigest bool `json:"source_digest,omitempty"`
	Distribute   bool `json:"distribute,omitempty"`

	Process bool `json:"process,omitempty"`

	ControlAddress string `json:"control_address,omitempty"`
	ControlToken   string `json:"control_token,omitempty"`

	Relay *RelayConfig `json:"relay,omitempty"`
}

type RelayConfig struct {
	Environment string   `json:"environment"`
	WorkerID    string   `json:"worker_id"`
	PublicKeys  []string `json:"public_keys,omitempty"`
}

func (c RelayConfig) Service() storageprobe.Config {
	return storageprobe.Config{Environment: c.Environment, WorkerID: c.WorkerID, PublicKeys: c.PublicKeys}
}

func ConfigFor(capabilities []string) Config {
	return Config{Multipart: slices.Contains(capabilities, contracts.TransferMultipartCapability),
		SourceDigest: slices.Contains(capabilities, contracts.TransferSourceDigestCapability),
		Distribute:   slices.Contains(capabilities, string(domain.KindTransferDistribute))}
}

func (c Config) Hosted() bool {
	return c.Multipart || c.SourceDigest || c.Distribute || c.Relay != nil
}

func (c Config) Kinds() []domain.Kind {
	var kinds []domain.Kind
	if c.Multipart {
		kinds = append(kinds, domain.KindTransferMultipart)
	}
	if c.SourceDigest {
		kinds = append(kinds, domain.KindTransferSourceDigest)
	}
	if c.Distribute {
		kinds = append(kinds, domain.KindTransferDistribute)
	}
	return kinds
}

func (c Config) Check() error {
	if !c.Hosted() {
		return errors.New("the Worker hosts no transfer kind and no storage probe relay")
	}
	if c.Distribute && strings.TrimSpace(c.ControlAddress) == "" {
		return errors.New("transfer.distribute in the transfer plane needs the Worker control address")
	}
	return nil
}

func Capabilities(capabilities []string) []string {
	var owned []string
	for _, capability := range capabilities {
		if strings.HasPrefix(capability, "transfer.") || capability == contracts.StorageProbeRelayCapability {
			owned = append(owned, capability)
		}
	}
	return owned
}
