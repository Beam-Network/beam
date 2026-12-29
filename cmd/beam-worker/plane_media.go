package main

import (
	"log"
	"strings"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/mediafleet"
	"github.com/Beam-Network/beam/internal/worker/node"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	roomhandler "github.com/Beam-Network/beam/internal/workload/handlers/room"
)

type mediaPlane struct {
	config mediaplane.Config

	fleet *mediafleet.Fleet

	process *node.MediaPlane
}

func setupMediaPlane(host *planeHost, f *workerFlags, capabilities []string, config mediaplane.Config) *mediaPlane {
	if err := validateRoomMediaStartup(capabilities, f.mediaAdvertiseURL); err != nil {
		log.Fatal(err)
	}
	plane := &mediaPlane{config: config}
	switch {
	case config.Hosted() && f.mediaPlane == "process":
		plane.process = node.NewMediaPlane()
		host.register(plane.process)
		host.addPlane(plane.spec(capabilities))
	case config.Hosted():
		built, err := mediaplane.Build(config)
		if err != nil {
			log.Fatal(err)
		}
		host.onClose(built.Close)
		host.register(built.Handler)
		plane.fleet = built.Fleet
	case contains(capabilities, "room.media"):
		host.isolate(roomhandler.NewHandler(roomhandler.Config{AllowPublicListeners: f.allowPublicNetwork}))
	}
	return plane
}

func (p *mediaPlane) binder() wcp.MediaBinder {
	switch {
	case p.process != nil && len(p.config.RoleCapabilities()) > 0:
		return p.process
	case p.fleet != nil:
		return p.fleet
	}
	return nil
}

func (p *mediaPlane) mode() string {
	switch {
	case p.process != nil:
		return "process"
	case p.config.Hosted():
		return "integrated"
	}
	return ""
}

func (p *mediaPlane) spec(capabilities []string) node.PlaneSpec {
	spec := node.PlaneSpec{Name: mediaplane.PlaneName, Capabilities: mediaCapabilities(capabilities),
		Config:              func() (any, error) { return p.config, nil },
		EnvironmentPrefixes: []string{node.MediaEnvironmentPrefix}, Face: p.process, Hooks: p.process.Hooks()}
	if p.config.WebRTC {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "media-signaling", Network: "tcp", Address: p.config.ListenAddress})
	}
	if len(p.config.RoleCapabilities()) > 0 {
		spec.Listeners = append(spec.Listeners, planes.Listener{Name: "media-https", Network: "tcp", Address: p.config.Roles.HTTPSAddr})
	}
	return spec
}

func mediaCapabilities(capabilities []string) []string {
	var media []string
	for _, capability := range capabilities {
		if capability == "room.media" || strings.HasPrefix(capability, "room.media.") {
			media = append(media, capability)
		}
	}
	return media
}
