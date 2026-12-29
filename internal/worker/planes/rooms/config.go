package rooms

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

const PlaneName = "rooms"

type Config struct {
	Datagram bool `json:"datagram,omitempty"`
	Message  bool `json:"message,omitempty"`
	Command  bool `json:"command,omitempty"`

	DirectMessage bool `json:"direct_message,omitempty"`
	DirectStream  bool `json:"direct_stream,omitempty"`

	DirectNet bool `json:"direct_net,omitempty"`

	Transfer       bool `json:"transfer,omitempty"`
	TransferDirect bool `json:"transfer_direct,omitempty"`
	TransferE2EE   bool `json:"transfer_e2ee,omitempty"`
	Storage        bool `json:"storage,omitempty"`

	MessageAddress      string `json:"message_address,omitempty"`
	MessageAdvertiseURL string `json:"message_advertise_url,omitempty"`

	TransferAddress      string `json:"transfer_address,omitempty"`
	TransferAdvertiseURL string `json:"transfer_advertise_url,omitempty"`

	StorageAddress      string `json:"storage_address,omitempty"`
	StorageAdvertiseURL string `json:"storage_advertise_url,omitempty"`

	NetAddress          string `json:"net_address,omitempty"`
	NetAdvertiseAddress string `json:"net_advertise_address,omitempty"`

	Isolate bool `json:"isolate,omitempty"`
}

func ConfigFromCapabilities(capabilities []string) Config {
	has := func(capability string) bool { return slices.Contains(capabilities, capability) }
	directMessage := has(contracts.RoomMessageDirectCapability)
	return Config{
		Datagram: has(string(domain.KindRoomDatagram)), Message: !directMessage && has(string(domain.KindRoomMessage)),
		Command: has(string(domain.KindRoomCommand)), DirectMessage: directMessage,
		DirectStream: has(contracts.RoomStreamDirectCapability), DirectNet: has(contracts.RoomNetDirectCapability),
		Transfer:       has(contracts.RoomTransferCapability),
		TransferDirect: has(contracts.RoomTransferDirectCapability), TransferE2EE: has(contracts.RoomTransferE2EECapability),
		Storage: has(contracts.RoomStorageCapability),
	}
}

func (c Config) Direct() bool { return c.DirectMessage || c.DirectStream }

func (c Config) Transfers() bool { return c.TransferDirect || c.Storage }

func (c Config) Hosted() bool {
	return c.Datagram || c.Message || c.Command || c.Direct() || c.DirectNet || c.Transfers()
}

func (c Config) Kinds() []domain.Kind {
	var kinds []domain.Kind
	if c.Datagram {
		kinds = append(kinds, domain.KindRoomDatagram)
	}
	if c.Message || c.DirectMessage {
		kinds = append(kinds, domain.KindRoomMessage)
	}
	if c.Command {
		kinds = append(kinds, domain.KindRoomCommand)
	}
	if c.DirectStream {
		kinds = append(kinds, domain.KindRoomStream)
	}
	if c.DirectNet {
		kinds = append(kinds, domain.KindRoomNet)
	}
	if c.Transfers() {
		kinds = append(kinds, domain.KindRoomTransfer)
	}
	return kinds
}

func (c Config) Check() error {
	if c.TransferDirect != c.TransferE2EE {
		return errors.New("room.transfer.direct.v1 and room.transfer.e2ee.v2 must be enabled together")
	}
	if c.Transfers() && !c.Transfer {
		return errors.New("room transfer endpoint capabilities require room.transfer")
	}
	if c.Storage && (c.StorageAddress == "" || c.StorageAdvertiseURL == "") {
		return errors.New("room.transfer.storage.v2 requires room-storage-addr and room-storage-advertise-url")
	}
	if c.Transfers() {
		if err := ValidateTransferAdvertiseURL(c.TransferAdvertiseURL); err != nil {
			return err
		}
	}
	if c.Direct() {
		if err := roomworkloadhandlers.ValidateDirectServerConfig(roomworkloadhandlers.DirectServerConfig{
			ListenAddress: c.MessageAddress, AdvertiseURL: c.MessageAdvertiseURL}); err != nil {
			return fmt.Errorf("direct room messages and streams require room-message-addr and room-message-advertise-url: %w", err)
		}
	}
	if c.DirectNet {
		if err := roomworkloadhandlers.ValidateNetServerConfig(roomworkloadhandlers.NetServerConfig{
			ListenAddress: c.NetAddress, AdvertiseAddress: c.NetAdvertiseAddress}); err != nil {
			return fmt.Errorf("room.net needs --room-net-port with --public-ip (or --room-net-addr and --room-net-advertise-addr): %w", err)
		}
	}
	return nil
}

func CheckCapabilities(capabilities []string) error {
	has := func(capability string) bool { return slices.Contains(capabilities, capability) }
	directMessage, directStream := has(contracts.RoomMessageDirectCapability), has(contracts.RoomStreamDirectCapability)
	if directMessage && !has(string(domain.KindRoomMessage)) {
		return errors.New("room.message.direct.v1 requires room.message")
	}
	if directStream && !has(string(domain.KindRoomStream)) {
		return errors.New("room.stream.direct.v1 requires room.stream")
	}
	if has(string(domain.KindRoomStream)) && !directStream {
		return errors.New("room.stream requires room.stream.direct.v1")
	}
	if directNet := has(contracts.RoomNetDirectCapability); directNet != has(string(domain.KindRoomNet)) {
		return errors.New("room.net and room.net.direct.v1 must be enabled together")
	}
	return nil
}

func ValidateTransferAdvertiseURL(advertiseURL string) error {
	if advertiseURL == "" {
		return nil
	}
	parsed, err := url.Parse(strings.ReplaceAll(advertiseURL, "{port}", "1"))
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return errors.New("room-transfer-advertise-url must be an http:// URL; the room-transfer listener serves plain HTTP")
	}
	return nil
}

var roomFamilies = []domain.Kind{domain.KindRoomTransfer, domain.KindRoomMessage, domain.KindRoomStream,
	domain.KindRoomDatagram, domain.KindRoomCommand, domain.KindRoomNet}

func Owns(capability string) bool {
	for _, kind := range roomFamilies {
		if capability == string(kind) || strings.HasPrefix(capability, string(kind)+".") {
			return true
		}
	}
	return false
}

func Capabilities(capabilities []string) []string {
	var owned []string
	for _, capability := range capabilities {
		if Owns(capability) {
			owned = append(owned, capability)
		}
	}
	return owned
}
