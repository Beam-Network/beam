package record

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	commandTimeout = 10 * time.Second
	layerSilence   = 2 * time.Second
	pliInterval    = time.Second
)

type upstream struct {
	env    *broadcast.Env
	writer *writer
	parent mc.TopologyNode

	pc       *webrtc.PeerConnection
	dc       *webrtc.DataChannel
	client   *http.Client
	resource string
	meter    *usage.Connection

	mu           sync.Mutex
	tracks       map[string]mc.Track
	participants map[string]mc.Participant
	welcomed     bool
	bindings     map[string]*binding
	bound        map[string]string
	idle         map[webrtc.RTPCodecType][]string
	selectors    map[string]*selector
	commands     map[string]chan commandReply
	commandID    int

	trigger chan struct{}
	failed  chan error
	fail    sync.Once
	done    chan struct{}
	closing sync.Once
}

type binding struct {
	trackID string
	rid     string
	spatial uint8
	kind    webrtc.RTPCodecType
	ssrc    atomic.Uint32
	fresh   atomic.Bool
}

type commandReply struct {
	kind   string
	sdp    string
	detail string
}

func newUpstream(env *broadcast.Env, w *writer, parent mc.TopologyNode) *upstream {
	return &upstream{env: env, writer: w, parent: parent, tracks: map[string]mc.Track{}, participants: map[string]mc.Participant{},
		bindings: map[string]*binding{}, bound: map[string]string{}, idle: map[webrtc.RTPCodecType][]string{},
		selectors: map[string]*selector{}, commands: map[string]chan commandReply{}, trigger: make(chan struct{}, 1),
		failed: make(chan error, 1), done: make(chan struct{})}
}

func (u *upstream) failWith(err error) {
	u.fail.Do(func() { u.failed <- err })
}

func (u *upstream) run(ctx context.Context, whep string) error {
	identity := mc.NodeIdentityPrefix + u.parent.NodeID
	u.meter = u.env.Usage.OpenWith(usage.ConnectionInfo{Identity: &identity, Direction: broadcast.DirectionIngress,
		Transport: broadcast.TransportUpstream, Detached: true}).Meter()
	defer u.close()
	if err := u.connect(ctx, whep); err != nil {
		return err
	}
	go u.negotiate(ctx)
	go u.maintain(ctx)
	select {
	case <-ctx.Done():
		return nil
	case err := <-u.failed:
		return err
	}
}

func (u *upstream) connect(ctx context.Context, whep string) error {
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
		ClockRate: 90000, RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}, PayloadType: 96},
		webrtc.RTPCodecTypeVideo); err != nil {
		return err
	}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus,
		ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}
	registry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
		return err
	}
	settings := webrtc.SettingEngine{}
	config := u.env.Config
	if config.PublicIP != "" {
		if err := settings.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{External: []string{config.PublicIP},
			AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace}); err != nil {
			return err
		}
	}
	if config.UDPPortMin != 0 {
		if err := settings.SetEphemeralUDPPortRange(config.UDPPortMin, config.UDPPortMax); err != nil {
			return err
		}
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(settings))
	u.client = broadcast.UpstreamClient(config, u.parent.TLSCertificateSHA256)
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: u.iceServers(ctx, whep), BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.pc = pc
	u.mu.Unlock()
	u.meter.FollowICE(pc, nil)
	ordered := true
	channel, err := pc.CreateDataChannel(mc.EventsChannelLabel, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		return err
	}
	u.dc = channel
	channel.OnMessage(func(message webrtc.DataChannelMessage) {
		if message.IsString {
			u.onEvent(message.Data)
		}
	})
	channel.OnClose(func() { u.failWith(errors.New("event channel closed")) })
	pc.OnTrack(u.onTrack)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			u.failWith(errors.New("sfu connection " + state.String()))
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, whep, strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/sdp")
	request.Header.Set("Authorization", "Bearer "+u.env.Node.ServiceToken())
	response, err := u.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		return fmt.Errorf("sfu WHEP: HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(answer)))
	}
	if location := response.Header.Get("Location"); location != "" {
		if base, err := url.Parse(whep); err == nil {
			if reference, err := url.Parse(location); err == nil {
				u.resource = base.ResolveReference(reference).String()
			}
		}
	}
	return pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(answer)})
}

func (u *upstream) iceServers(ctx context.Context, whep string) []webrtc.ICEServer {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(whep, "/whep")+"/ice", nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+u.env.Node.ServiceToken())
	response, err := u.client.Do(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	var ice mc.ICEResponse
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&ice) != nil {
		return nil
	}
	var servers []webrtc.ICEServer
	for _, server := range ice.ICEServers {
		entry := webrtc.ICEServer{URLs: server.URLs}
		if server.Username != nil && server.Credential != nil {
			entry.Username, entry.Credential = *server.Username, *server.Credential
		}
		servers = append(servers, entry)
	}
	return servers
}

func (u *upstream) close() {
	u.closing.Do(func() {
		close(u.done)
		u.mu.Lock()
		pc := u.pc
		for id, reply := range u.commands {
			close(reply)
			delete(u.commands, id)
		}
		u.mu.Unlock()
		if u.resource != "" && u.client != nil {
			go func() {
				request, err := http.NewRequest(http.MethodDelete, u.resource, nil)
				if err != nil {
					return
				}
				request.Header.Set("Authorization", "Bearer "+u.env.Node.ServiceToken())
				if response, err := u.client.Do(request); err == nil {
					_ = response.Body.Close()
				}
			}()
		}
		if pc != nil {
			_ = pc.Close()
		}
		u.meter.Close()
	})
}
