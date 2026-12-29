package record

import (
	"context"
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type wantedLayer struct {
	trackID string
	rid     string
	spatial uint8
	kind    webrtc.RTPCodecType
}

func (u *upstream) negotiate(ctx context.Context) {
	open := make(chan struct{})
	var once sync.Once
	u.dc.OnOpen(func() { once.Do(func() { close(open) }) })
	if u.dc.ReadyState() == webrtc.DataChannelStateOpen {
		once.Do(func() { close(open) })
	}
	select {
	case <-open:
	case <-ctx.Done():
		return
	case <-u.done:
		return
	case <-time.After(commandTimeout):
		u.failWith(errors.New("the events channel did not open"))
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.done:
			return
		case <-u.trigger:
		case <-time.After(2 * time.Second):
		}
		if err := u.bindMissing(); err != nil {
			select {
			case <-u.done:
				return
			default:
			}
			log.Printf("media record %s: binding tracks of %s: %v", u.env.Node.NodeID, u.parent.NodeID, err)
		}
	}
}

func recordable(track mc.Track) bool {
	return track.Kind == "audio" && track.Codec == "opus" || track.Kind == "video" && track.Codec == "vp8"
}

func (u *upstream) missing() []wantedLayer {
	u.mu.Lock()
	defer u.mu.Unlock()
	ids := make([]string, 0, len(u.tracks))
	for id, track := range u.tracks {
		if recordable(track) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var wanted []wantedLayer
	for _, id := range ids {
		track := u.tracks[id]
		layers := []wantedLayer{{trackID: id, kind: webrtc.RTPCodecTypeAudio}}
		if track.Kind == "video" {
			layers = []wantedLayer{{trackID: id, kind: webrtc.RTPCodecTypeVideo}}
			if len(track.Layers) > 0 {
				layers = layers[:0]
				for _, layer := range track.Layers {
					layers = append(layers, wantedLayer{trackID: id, rid: layer.RID, spatial: uint8(min(max(layer.Spatial, 0), 2)),
						kind: webrtc.RTPCodecTypeVideo})
				}
			}
		}
		for _, layer := range layers {
			if _, ok := u.bound[id+"/"+layer.rid]; !ok {
				wanted = append(wanted, layer)
			}
		}
	}
	return wanted
}

func (u *upstream) bindMissing() error {
	wanted := u.missing()
	if len(wanted) == 0 {
		return nil
	}
	var fresh []wantedLayer
	for _, layer := range wanted {
		mid := ""
		u.mu.Lock()
		if idle := u.idle[layer.kind]; len(idle) > 0 {
			mid, u.idle[layer.kind] = idle[0], idle[1:]
		}
		u.mu.Unlock()
		if mid == "" {
			fresh = append(fresh, layer)
			continue
		}
		if err := u.subscribe(layer, mid); err != nil {
			return err
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	transceivers := make([]*webrtc.RTPTransceiver, 0, len(fresh))
	for _, layer := range fresh {
		transceiver, err := u.pc.AddTransceiverFromKind(layer.kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			return err
		}
		transceivers = append(transceivers, transceiver)
	}
	offer, err := u.pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	if err := u.pc.SetLocalDescription(offer); err != nil {
		return err
	}
	reply, err := u.command(map[string]any{"type": "offer", "sdp": u.pc.LocalDescription().SDP})
	if err != nil {
		return err
	}
	if err := u.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: reply.sdp}); err != nil {
		return err
	}
	for index, transceiver := range transceivers {
		if err := u.subscribe(fresh[index], transceiver.Mid()); err != nil {
			return err
		}
	}
	return nil
}

func (u *upstream) subscribe(layer wantedLayer, mid string) error {
	value := &binding{trackID: layer.trackID, rid: layer.rid, spatial: layer.spatial, kind: layer.kind}
	value.fresh.Store(true)
	u.mu.Lock()
	if _, published := u.tracks[layer.trackID]; !published {
		u.idle[layer.kind] = append(u.idle[layer.kind], mid)
		u.mu.Unlock()
		return nil
	}
	u.bindings[mid] = value
	u.bound[layer.trackID+"/"+layer.rid] = mid
	if layer.kind == webrtc.RTPCodecTypeVideo {
		if u.selectors[layer.trackID] == nil {
			u.selectors[layer.trackID] = newSelector()
		}
		u.selectors[layer.trackID].bind(value, time.Now())
	}
	u.mu.Unlock()

	var rid any
	if layer.rid != "" {
		rid = layer.rid
	}
	if _, err := u.command(map[string]any{"type": "subscribe", "track_id": layer.trackID, "mid": mid, "rid": rid,
		"max_spatial": nil, "max_temporal": nil, "width": nil, "height": nil}); err != nil {
		u.releaseMID(mid)
		return err
	}
	return nil
}

func (u *upstream) unbindTrack(trackID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.tracks, trackID)
	delete(u.selectors, trackID)
	for key, mid := range u.bound {
		if strings.HasPrefix(key, trackID+"/") {
			delete(u.bound, key)
			if value := u.bindings[mid]; value != nil {
				delete(u.bindings, mid)
				u.idle[value.kind] = append(u.idle[value.kind], mid)
			}
		}
	}
}

func (u *upstream) releaseMID(mid string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	value := u.bindings[mid]
	if value == nil {
		return
	}
	delete(u.bindings, mid)
	delete(u.bound, value.trackID+"/"+value.rid)
	if selector := u.selectors[value.trackID]; selector != nil {
		selector.unbind(value)
	}
	u.idle[value.kind] = append(u.idle[value.kind], mid)
}
