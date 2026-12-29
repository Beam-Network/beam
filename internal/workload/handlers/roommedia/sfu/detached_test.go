package sfu

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/pion/webrtc/v4"
)

func testSession(t *testing.T, role string, grace time.Duration) (*Session, *eventChannel) {
	t.Helper()
	session := &Session{opts: Options{SessionID: "msn_test", NodeID: "sfu-1", Role: role, PublisherGrace: grace,
		SessionEvent: func(any) {}, Logf: func(string, ...any) {}},
		participants: map[string]*Participant{}, identities: map[string]*Participant{}, tracks: map[string]*Track{},
		publishers: map[string]*publisherConn{}, subscribers: map[string]*subscriberConn{}, children: map[string]bool{}}
	channel := &eventChannel{ready: true, signal: make(chan struct{}, 64), low: make(chan struct{}, 1)}
	viewer := &subscriberConn{id: "w_viewer", session: session}
	viewer.eventsPtr.Store(channel)
	session.subscribers[viewer.id] = viewer
	return session, channel
}

func events(t *testing.T, channel *eventChannel, eventType string) [][]byte {
	t.Helper()
	channel.mu.Lock()
	defer channel.mu.Unlock()
	var matched [][]byte
	for _, message := range channel.queue {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(message, &head) == nil && head.Type == eventType {
			matched = append(matched, message)
		}
	}
	channel.queue = nil
	return matched
}

func trackState(t *testing.T, message []byte) mediacontracts.TrackStateEvent {
	t.Helper()
	var event mediacontracts.TrackStateEvent
	if err := mediacontracts.UnmarshalStrict(message, &event); err != nil {
		t.Fatalf("track_state does not match the contract: %v (%s)", err, message)
	}
	return event
}

func publishing(t *testing.T, session *Session) (*Participant, *publisherConn, *Track) {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	participant := &Participant{info: mediacontracts.Participant{ParticipantID: "p_leaver", Identity: "user-1", Role: "publish"},
		whips: map[string]*publisherConn{}, grants: map[string]grant{}, announced: true, role: "publish"}
	conn := &publisherConn{id: "r_1", session: session, participant: participant, pc: pc, tracks: map[string]*Track{}}
	track := &Track{session: session, kind: webrtc.RTPCodecTypeVideo, info: mediacontracts.Track{TrackID: "t_cam", ParticipantID: "p_leaver",
		Kind: "video", Source: "camera", Codec: "vp8", Layers: []mediacontracts.SimulcastLayer{}}}
	track.attach(conn)
	conn.tracks["0"] = track
	participant.whips[conn.id] = conn
	session.mu.Lock()
	session.participants[participant.info.ParticipantID] = participant
	session.publishers[conn.id] = conn
	session.tracks[track.info.TrackID] = track
	session.mu.Unlock()
	return participant, conn, track
}

func TestLostPublisherTracksAreDetachedUntilGraceEnd(t *testing.T) {
	session, channel := testSession(t, mediacontracts.RoleSFU, 150*time.Millisecond)
	_, conn, track := publishing(t, session)
	before := time.Now()
	conn.lost()

	sent := events(t, channel, "track_state")
	if len(sent) != 1 {
		t.Fatalf("track_state events %d, want 1", len(sent))
	}
	event := trackState(t, sent[0])
	if event.TrackID != "t_cam" || event.ParticipantID != "p_leaver" || event.State != mediacontracts.TrackDetached || event.GraceUntilMS == nil {
		t.Fatalf("track_state %+v", event)
	}
	if until := *event.GraceUntilMS; until < before.Add(150*time.Millisecond).UnixMilli() || until > time.Now().Add(150*time.Millisecond).UnixMilli() {
		t.Fatalf("grace_until_ms %d outside the grace", until)
	}
	session.mu.RLock()
	_, tracks := session.snapshotLocked()
	session.mu.RUnlock()
	if len(tracks) != 1 || !tracks[0].Detached() || tracks[0].GraceUntilMS == nil || *tracks[0].GraceUntilMS != *event.GraceUntilMS {
		t.Fatalf("welcome tracks %+v, want the detached track with its grace end", tracks)
	}
	encoded, err := mediacontracts.MarshalWire(mediacontracts.TrackPublishedEvent{EventHeader: mediacontracts.EventHeader{Type: "track_published", Seq: 1, TSMS: 1},
		Track: tracks[0]})
	if err != nil {
		t.Fatal(err)
	}
	var decoded mediacontracts.TrackPublishedEvent
	if err := mediacontracts.UnmarshalStrict(encoded, &decoded); err != nil {
		t.Fatalf("a detached track does not round-trip the contract: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		session.mu.RLock()
		_, published := session.tracks[track.ID()]
		session.mu.RUnlock()
		if !published {
			if len(events(t, channel, "track_unpublished")) != 1 {
				t.Fatal("no track_unpublished at the grace end")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the detached track was not unpublished at the grace end")
}

func TestReattachedTrackIsLiveAgain(t *testing.T) {
	session, channel := testSession(t, mediacontracts.RoleSFU, time.Minute)
	participant, conn, track := publishing(t, session)
	conn.lost()
	t.Cleanup(func() {
		if participant.graceEnd != nil {
			participant.graceEnd.Stop()
		}
	})
	events(t, channel, "track_state")
	session.mu.Lock()
	if session.detachedTrackLocked(participant, "camera", "video") != track {
		session.mu.Unlock()
		t.Fatal("the lost track is not offered for reattachment")
	}
	next := &publisherConn{id: "r_2", session: session, participant: participant, tracks: map[string]*Track{}}
	if track.attach(next) {
		session.broadcastLocked(track.stateEvent(), nil)
	}
	session.mu.Unlock()
	sent := events(t, channel, "track_state")
	if len(sent) != 1 {
		t.Fatalf("track_state events %d, want 1", len(sent))
	}
	if event := trackState(t, sent[0]); event.State != mediacontracts.TrackLive || event.GraceUntilMS != nil {
		t.Fatalf("track_state %+v, want live without grace", event)
	}
	if info := track.Info(); info.Detached() || info.GraceUntilMS != nil {
		t.Fatalf("track %+v still detached", info)
	}
}

func TestRelayMirrorsTrackState(t *testing.T) {
	session, channel := testSession(t, mediacontracts.RoleRelay, time.Minute)
	info := mediacontracts.Track{TrackID: "t_cam", ParticipantID: "p_leaver", Kind: "video", Source: "camera", Codec: "vp8",
		Layers: []mediacontracts.SimulcastLayer{}}
	session.UpsertRemoteTrack(info)
	events(t, channel, "track_published")
	until := time.Now().Add(30 * time.Second).UnixMilli()
	session.SetTrackState("t_cam", mediacontracts.TrackDetached, &until)
	sent := events(t, channel, "track_state")
	if len(sent) != 1 || trackState(t, sent[0]).State != mediacontracts.TrackDetached {
		t.Fatalf("relay forwarded %d track_state, want one detached", len(sent))
	}
	session.SetTrackState("t_cam", mediacontracts.TrackDetached, &until)
	if len(events(t, channel, "track_state")) != 0 {
		t.Fatal("an unchanged state was forwarded again")
	}

	session.UpsertRemoteTrack(info)
	sent = events(t, channel, "track_state")
	if len(sent) != 1 || trackState(t, sent[0]).State != mediacontracts.TrackLive {
		t.Fatalf("relay forwarded %d track_state, want one live", len(sent))
	}
}

func TestPublisherGraceIsClampedToTheSpec(t *testing.T) {
	for _, entry := range []struct {
		in, want time.Duration
		clamped  bool
	}{{0, 30 * time.Second, false}, {10 * time.Second, 10 * time.Second, false}, {30 * time.Second, 30 * time.Second, false},
		{60 * time.Second, 30 * time.Second, true}} {
		if got, clamped := ClampPublisherGrace(entry.in); got != entry.want || clamped != entry.clamped {
			t.Errorf("ClampPublisherGrace(%s) = %s, %v; want %s, %v", entry.in, got, clamped, entry.want, entry.clamped)
		}
	}
	factory, err := NewAPIFactory(Network{})
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	session, err := NewSession(Options{SessionID: "msn_test", NodeID: "sfu-1", Role: mediacontracts.RoleSFU, Factory: factory,
		PublisherGrace: time.Minute, Logf: func(format string, args ...any) { logged = append(logged, format) }})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if session.opts.PublisherGrace != MaxPublisherGrace || len(logged) != 1 {
		t.Fatalf("grace %s, logs %v: a 60 s grace must be clamped to 30 s and logged", session.opts.PublisherGrace, logged)
	}
}
