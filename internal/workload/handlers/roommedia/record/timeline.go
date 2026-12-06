package record

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

var (
	participantIDPattern = regexp.MustCompile(`^p_[A-Za-z0-9_-]{1,40}$`)
	trackIDPattern       = regexp.MustCompile(`^t_[A-Za-z0-9_-]{1,40}$`)
	identityPattern      = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
	timelineCodecs       = []string{"opus", "vp8", "vp9", "h264", "h265", "av1"}
)

func timelineParticipant(participant mc.Participant) (mc.RecordParticipant, bool) {
	value := mc.RecordParticipant{ParticipantID: participant.ParticipantID, Identity: participant.Identity,
		Kind: participant.ParticipantKind(), Role: participant.Role}
	valid := participantIDPattern.MatchString(value.ParticipantID) && identityPattern.MatchString(value.Identity) &&
		slices.Contains(mc.ParticipantKinds, value.Kind) &&
		(value.Role == mc.RoleSubscribe || value.Role == mc.RolePublish || value.Role == mc.RoleAdmin)
	return value, valid
}

func timelineTrack(track mc.Track) (mc.RecordTrack, bool) {
	value := mc.RecordTrack{TrackID: track.TrackID, ParticipantID: track.ParticipantID, Kind: track.Kind, Source: track.Source,
		Codec: track.Codec, Muted: track.Muted}
	valid := trackIDPattern.MatchString(value.TrackID) && participantIDPattern.MatchString(value.ParticipantID) &&
		(value.Kind == "audio" || value.Kind == "video") && slices.Contains(mc.TrackSources, value.Source) &&
		slices.Contains(timelineCodecs, value.Codec)
	return value, valid
}

type roster struct {
	participants map[string]mc.RecordParticipant
	tracks       map[string]mc.RecordTrack
}

func newRoster() roster {
	return roster{participants: map[string]mc.RecordParticipant{}, tracks: map[string]mc.RecordTrack{}}
}

type rosterLine struct {
	Participants []mc.RecordParticipant `json:"participants"`
	Tracks       []mc.RecordTrack       `json:"tracks"`
}

func (r roster) line() rosterLine {
	line := rosterLine{Participants: make([]mc.RecordParticipant, 0, len(r.participants)), Tracks: make([]mc.RecordTrack, 0, len(r.tracks))}
	for _, participant := range r.participants {
		line.Participants = append(line.Participants, participant)
	}
	for _, track := range r.tracks {
		line.Tracks = append(line.Tracks, track)
	}
	sort.Slice(line.Participants, func(i, j int) bool { return line.Participants[i].ParticipantID < line.Participants[j].ParticipantID })
	sort.Slice(line.Tracks, func(i, j int) bool { return line.Tracks[i].TrackID < line.Tracks[j].TrackID })
	return line
}

func rosterOf(line rosterLine) roster {
	value := newRoster()
	for _, participant := range line.Participants {
		value.participants[participant.ParticipantID] = participant
	}
	for _, track := range line.Tracks {
		value.tracks[track.TrackID] = track
	}
	return value
}

func (r roster) clone() roster { return rosterOf(r.line()) }

func (r roster) apply(event mc.RecordTimelineEvent) {
	switch event.Type {
	case mc.RecordEventState:
		clear(r.participants)
		clear(r.tracks)
		for _, participant := range event.Participants {
			r.participants[participant.ParticipantID] = participant
		}
		for _, track := range event.Tracks {
			r.tracks[track.TrackID] = track
		}
	case mc.RecordEventParticipantJoined:
		r.participants[event.Participant.ParticipantID] = *event.Participant
	case mc.RecordEventParticipantLeft:
		delete(r.participants, event.ParticipantID)
		for id, track := range r.tracks {
			if track.ParticipantID == event.ParticipantID {
				delete(r.tracks, id)
			}
		}
	case mc.RecordEventTrackPublished:
		r.tracks[event.Track.TrackID] = *event.Track
	case mc.RecordEventTrackUnpublished:
		delete(r.tracks, event.TrackID)
	case mc.RecordEventTrackMuted, mc.RecordEventTrackUnmuted:
		if track, ok := r.tracks[event.TrackID]; ok {
			track.Muted = event.Type == mc.RecordEventTrackMuted
			r.tracks[event.TrackID] = track
		}
	}
}

func stateEvent(now roster) mc.RecordTimelineEvent {
	line := now.line()
	if len(line.Participants) > mc.RecordStateMaxParticipants {
		line.Participants = line.Participants[:mc.RecordStateMaxParticipants]
	}
	if len(line.Tracks) > mc.RecordStateMaxTracks {
		line.Tracks = line.Tracks[:mc.RecordStateMaxTracks]
	}
	return mc.RecordTimelineEvent{Type: mc.RecordEventState, Participants: line.Participants, Tracks: line.Tracks}
}

func changes(before, after roster) []mc.RecordTimelineEvent {
	var events []mc.RecordTimelineEvent
	line := after.line()
	for _, participant := range line.Participants {
		if _, known := before.participants[participant.ParticipantID]; !known {
			events = append(events, mc.RecordTimelineEvent{Type: mc.RecordEventParticipantJoined, Participant: &participant})
		}
	}
	previous := before.line()
	for _, track := range previous.Tracks {
		if _, kept := after.tracks[track.TrackID]; !kept {
			events = append(events, mc.RecordTimelineEvent{Type: mc.RecordEventTrackUnpublished, TrackID: track.TrackID,
				ParticipantID: track.ParticipantID})
		}
	}
	for _, participant := range previous.Participants {
		if _, kept := after.participants[participant.ParticipantID]; !kept {
			events = append(events, mc.RecordTimelineEvent{Type: mc.RecordEventParticipantLeft, ParticipantID: participant.ParticipantID})
		}
	}
	for _, track := range line.Tracks {
		known, ok := before.tracks[track.TrackID]
		switch {
		case !ok:
			events = append(events, mc.RecordTimelineEvent{Type: mc.RecordEventTrackPublished, Track: &track})
		case known.Muted != track.Muted:
			events = append(events, muteEvent(track.TrackID, track.ParticipantID, track.Muted))
		}
	}
	return events
}

func muteEvent(trackID, participantID string, muted bool) mc.RecordTimelineEvent {
	kind := mc.RecordEventTrackUnmuted
	if muted {
		kind = mc.RecordEventTrackMuted
	}
	return mc.RecordTimelineEvent{Type: kind, TrackID: trackID, ParticipantID: participantID}
}

func speakersEvent(speakers []mc.Speaker, dominant *string) (mc.RecordTimelineEvent, string) {
	event := mc.RecordTimelineEvent{Type: mc.RecordEventActiveSpeakers, Speakers: []mc.RecordSpeaker{}}
	var key strings.Builder
	for _, speaker := range speakers {
		if len(event.Speakers) == 16 {
			break
		}
		if participantIDPattern.MatchString(speaker.ParticipantID) && trackIDPattern.MatchString(speaker.TrackID) {
			event.Speakers = append(event.Speakers, mc.RecordSpeaker{ParticipantID: speaker.ParticipantID, TrackID: speaker.TrackID})
			key.WriteString(speaker.ParticipantID + "/" + speaker.TrackID + ",")
		}
	}
	if dominant != nil && participantIDPattern.MatchString(*dominant) {
		value := *dominant
		event.DominantID = &value
		key.WriteString("=" + value)
	}
	return event, key.String()
}
