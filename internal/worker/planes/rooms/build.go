package rooms

import (
	"errors"
	"fmt"

	"github.com/Beam-Network/beam/internal/worker/subsystem"
	roomtransferhandler "github.com/Beam-Network/beam/internal/workload/handlers/roomtransfer"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type Plane struct {
	Handlers []runtime.Handler

	Direct *roomworkloadhandlers.DirectServer

	Net     *roomworkloadhandlers.NetServer
	closers []func() error
}

func (p *Plane) Close() error {
	if p == nil {
		return nil
	}
	var failures []error
	for index := len(p.closers) - 1; index >= 0; index-- {
		failures = append(failures, p.closers[index]())
	}
	p.closers = nil
	return errors.Join(failures...)
}

type Options struct {
	SharedDirect *roomworkloadhandlers.DirectServer
}

func Build(config Config, options Options) (*Plane, error) {
	if err := config.Check(); err != nil {
		return nil, err
	}
	plane := &Plane{}
	isolate := func(handler runtime.Handler) error {
		if config.Isolate {
			isolated, err := subsystem.NewProcessHandler(handler, subsystem.Config{})
			if err != nil {
				return err
			}
			handler = isolated
		}
		plane.Handlers = append(plane.Handlers, handler)
		return nil
	}
	fail := func(err error) (*Plane, error) {
		_ = plane.Close()
		return nil, err
	}

	if config.Datagram {
		if err := isolate(roomworkloadhandlers.NewDatagramHandler(nil)); err != nil {
			return fail(err)
		}
	}
	if config.Message && !config.DirectMessage {
		if err := isolate(roomworkloadhandlers.NewMessageHandler(nil)); err != nil {
			return fail(err)
		}
	}
	if config.Command {
		if err := isolate(roomworkloadhandlers.NewCommandHandler(nil)); err != nil {
			return fail(err)
		}
	}
	if config.Direct() {

		direct := options.SharedDirect
		if direct == nil {
			direct = roomworkloadhandlers.NewDirectServer(roomworkloadhandlers.DirectServerConfig{
				ListenAddress: config.MessageAddress, AdvertiseURL: config.MessageAdvertiseURL})
			if err := direct.Listen(); err != nil {
				return fail(fmt.Errorf("room-message-addr: %w", err))
			}
			plane.closers = append(plane.closers, direct.Close)
		}
		plane.Direct = direct
		if config.DirectMessage {
			plane.Handlers = append(plane.Handlers, roomworkloadhandlers.NewDirectMessageHandler(direct))
		}
		if config.DirectStream {
			plane.Handlers = append(plane.Handlers, roomworkloadhandlers.NewDirectStreamHandler(direct))
		}
	}
	if config.DirectNet {

		server := roomworkloadhandlers.NewNetServer(roomworkloadhandlers.NetServerConfig{
			ListenAddress: config.NetAddress, AdvertiseAddress: config.NetAdvertiseAddress})
		if err := server.Listen(); err != nil {
			return fail(fmt.Errorf("room-net-addr: %w", err))
		}
		plane.closers = append(plane.closers, server.Close)
		plane.Net = server
		plane.Handlers = append(plane.Handlers, roomworkloadhandlers.NewDirectNetHandler(server))
	}
	if config.Transfers() {
		transfer := roomtransferhandler.NewHandler(roomtransferhandler.Config{ListenAddress: config.TransferAddress,
			AdvertiseURL: config.TransferAdvertiseURL, StorageListenAddress: config.StorageAddress,
			StorageAdvertiseURL: config.StorageAdvertiseURL})
		plane.closers = append(plane.closers, transfer.Close)
		if config.Storage {
			if err := transfer.PrepareStorageListener(); err != nil {
				return fail(err)
			}
		}

		plane.Handlers = append(plane.Handlers, transfer)
	}
	return plane, nil
}
