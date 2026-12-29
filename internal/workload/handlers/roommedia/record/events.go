package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func (u *upstream) onEvent(data []byte) {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &head) != nil {
		return
	}
	switch head.Type {
	case "welcome":
		var event mc.WelcomeEvent
		if json.Unmarshal(data, &event) == nil {
			u.mirror(event.Participants, event.Tracks, event.SnapshotComplete)
		}
	case "snapshot":
		var event mc.SnapshotEvent
		if json.Unmarshal(data, &event) == nil {
			u.mirror(event.Participants, event.Tracks, event.Complete)
		}
	case "participant_joined", "participant_updated":
		var event mc.ParticipantEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.mu.Lock()
		welcomed := u.welcomed
		if !welcomed {
			u.participants[event.Participant.ParticipantID] = event.Participant
		}
		u.mu.Unlock()

		if participant, ok := timelineParticipant(event.Participant); ok && welcomed && head.Type == "participant_joined" {
			u.writer.event(mc.RecordTimelineEvent{Type: mc.RecordEventParticipantJoined, Participant: &participant})
		}
	case "participant_left":
		var event mc.ParticipantLeftEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.mu.Lock()
		welcomed := u.welcomed
		delete(u.participants, event.ParticipantID)
		u.mu.Unlock()
		if welcomed {
			u.writer.event(mc.RecordTimelineEvent{Type: mc.RecordEventParticipantLeft, ParticipantID: event.ParticipantID})
		}
	case "track_published":
		var event mc.TrackPublishedEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.mu.Lock()
		u.tracks[event.Track.TrackID] = event.Track
		welcomed := u.welcomed
		u.mu.Unlock()
		if track, ok := timelineTrack(event.Track); ok && welcomed {
			u.writer.event(mc.RecordTimelineEvent{Type: mc.RecordEventTrackPublished, Track: &track})
		}
		u.poke()
	case "track_unpublished":
		var event mc.TrackUnpublishedEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.unbindTrack(event.TrackID)
		u.writer.closeTrack(event.TrackID)
		u.mu.Lock()
		welcomed := u.welcomed
		u.mu.Unlock()
		if welcomed {
			u.writer.event(mc.RecordTimelineEvent{Type: mc.RecordEventTrackUnpublished, TrackID: event.TrackID,
				ParticipantID: event.ParticipantID})
		}
	case "track_muted":
		var event mc.TrackMutedEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.mu.Lock()
		if track, ok := u.tracks[event.TrackID]; ok {
			track.Muted = event.Muted
			u.tracks[event.TrackID] = track
		}
		welcomed := u.welcomed
		u.mu.Unlock()
		if welcomed {
			u.writer.event(muteEvent(event.TrackID, event.ParticipantID, event.Muted))
		}
	case "active_speakers":
		var event mc.ActiveSpeakersEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		u.mu.Lock()
		welcomed := u.welcomed
		u.mu.Unlock()
		if welcomed {
			u.writer.activeSpeakers(event.Speakers, event.DominantID)
		}
	case "answer":
		var event mc.AnswerEvent
		if json.Unmarshal(data, &event) == nil {
			u.reply(event.ID, commandReply{kind: "answer", sdp: event.SDP})
		}
	case "ack":
		var event mc.AckEvent
		if json.Unmarshal(data, &event) == nil {
			u.reply(event.ID, commandReply{kind: "ack"})
		}
	case "error":
		var event mc.ErrorEvent
		if json.Unmarshal(data, &event) == nil && event.ID != nil {
			detail := event.Code
			if event.Detail != nil {
				detail += ": " + *event.Detail
			}
			u.reply(*event.ID, commandReply{kind: "error", detail: detail})
		}
	case "slot_released":
		var event mc.SlotReleasedEvent
		if json.Unmarshal(data, &event) == nil {
			u.releaseMID(event.MID)
		}
	case "migrate", "connection_closed", "kicked":
		go u.failWith(errors.New("the sfu ended the connection (" + head.Type + ")"))
	}
}

func (u *upstream) mirror(participants []mc.Participant, tracks []mc.Track, complete bool) {
	u.mu.Lock()
	for _, participant := range participants {
		u.participants[participant.ParticipantID] = participant
	}
	for _, track := range tracks {
		u.tracks[track.TrackID] = track
	}
	var now roster
	first := complete && !u.welcomed
	if first {
		u.welcomed = true
		now = newRoster()
		for _, participant := range u.participants {
			if value, ok := timelineParticipant(participant); ok {
				now.participants[value.ParticipantID] = value
			}
		}
		for _, track := range u.tracks {
			if value, ok := timelineTrack(track); ok {
				now.tracks[value.TrackID] = value
			}
		}
		u.participants = map[string]mc.Participant{}
	}
	u.mu.Unlock()
	if first {
		u.writer.snapshot(now)
	}
	u.poke()
}

func (u *upstream) poke() {
	select {
	case u.trigger <- struct{}{}:
	default:
	}
}

func (u *upstream) reply(id string, value commandReply) {
	u.mu.Lock()
	channel := u.commands[id]
	delete(u.commands, id)
	u.mu.Unlock()
	if channel != nil {
		channel <- value
		close(channel)
	}
}

func (u *upstream) command(value map[string]any) (commandReply, error) {
	reply := make(chan commandReply, 1)
	u.mu.Lock()
	select {
	case <-u.done:
		u.mu.Unlock()
		return commandReply{}, errors.New("connection closed")
	default:
	}
	u.commandID++
	id := fmt.Sprintf("r%d", u.commandID)
	u.commands[id] = reply
	u.mu.Unlock()
	value["id"] = id
	encoded, err := json.Marshal(value)
	if err != nil {
		return commandReply{}, err
	}
	if err := u.dc.SendText(string(encoded)); err != nil {
		return commandReply{}, err
	}
	select {
	case result, ok := <-reply:
		if !ok {
			return commandReply{}, errors.New("connection closed")
		}
		if result.kind == "error" {
			return result, errors.New(result.detail)
		}
		return result, nil
	case <-time.After(commandTimeout):
		u.mu.Lock()
		delete(u.commands, id)
		u.mu.Unlock()
		return commandReply{}, errors.New("command timed out")
	case <-u.done:
		return commandReply{}, errors.New("connection closed")
	}
}
