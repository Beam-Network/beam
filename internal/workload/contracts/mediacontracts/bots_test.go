package mediacontracts

import "testing"

func TestParticipantKindDefaultsToHuman(t *testing.T) {
	if got := ParticipantKindOf(TokenClaims{}); got != KindHuman {
		t.Fatalf("token without kind: got %q", got)
	}
	bot := KindBot
	if got := ParticipantKindOf(TokenClaims{Kind: &bot}); got != KindBot {
		t.Fatalf("bot token: got %q", got)
	}
	if got := (Participant{}).ParticipantKind(); got != KindHuman {
		t.Fatalf("participant without kind: got %q", got)
	}
}

func TestOpusFmtpFor(t *testing.T) {
	if got := OpusFmtpFor(TrackSourceMusic); got != "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1" {
		t.Fatalf("music: %q", got)
	}
	for _, source := range []string{"microphone", "screen_audio", "custom"} {
		if got := OpusFmtpFor(source); got != "minptime=10;useinbandfec=1;usedtx=1" {
			t.Fatalf("%s: %q", source, got)
		}
	}
}

func TestValidateParticipant(t *testing.T) {
	for name, participant := range map[string]Participant{
		"absent":     {},
		"human":      {Kind: KindHuman, Activities: []string{ActivityAssisting}},
		"bot-all":    {Kind: KindBot, Activities: []string{ActivityRecording, ActivityTranscribing, ActivityTranslating, ActivityAssisting}},
		"empty-list": {Activities: []string{}},
	} {
		if err := ValidateParticipant(participant); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, participant := range map[string]Participant{
		"kind-unknown":  {Kind: "agent"},
		"kind-case":     {Kind: "Bot"},
		"activity":      {Activities: []string{"singing"}},
		"duplicate":     {Activities: []string{ActivityAssisting, ActivityAssisting}},
		"five":          {Activities: []string{ActivityRecording, ActivityTranscribing, ActivityTranslating, ActivityAssisting, "x"}},
		"activity-case": {Activities: []string{"Recording"}},
	} {
		if ValidateParticipant(participant) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParticipantWireOmitsDefaults(t *testing.T) {
	data, err := MarshalWire(Participant{ParticipantID: "p_7", Identity: "user-42", Role: RolePublish, Activities: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"participant_id":"p_7","identity":"user-42","name":null,"role":"publish","meta":null,"joined_at_ms":0}`; string(data) != want {
		t.Fatalf("a human participant without activities is written as before S63: got %s", data)
	}
	var decoded Participant
	if err := UnmarshalStrict([]byte(`{"participant_id":"p_7","identity":"user-42","name":null,"role":"publish","meta":null,"joined_at_ms":0,"activities":[]}`), &decoded); err == nil {
		t.Fatal("an empty activities list is written as an absent one, never []")
	}
}

func TestSetActivitiesCommandWire(t *testing.T) {
	data, err := MarshalWire(SetActivitiesCommand{CommandHeader: CommandHeader{Type: "set_activities", ID: "a-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"set_activities","id":"a-1","activities":[]}`; string(data) != want {
		t.Fatalf("clearing command: got %s", data)
	}
	if SetActivitiesError("", []string{ActivityRecording}) != "forbidden" || SetActivitiesError(KindBot, []string{ActivityRecording}) != "" {
		t.Fatal("recording is a bot-only activity")
	}
}

func TestParticipantUpdatedDataAlwaysNamesKind(t *testing.T) {
	data, err := MarshalWire(ParticipantUpdatedData{SessionID: "msn_x", ParticipantID: "p_7", Identity: "a<b>&c", Role: RolePublish})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"session_id":"msn_x","participant_id":"p_7","identity":"a<b>&c","role":"publish","kind":"human","activities":[]}`; string(data) != want {
		t.Fatalf("got %s", data)
	}
	var decoded ParticipantUpdatedData
	if UnmarshalStrict([]byte(`{"session_id":"msn_x","participant_id":"p_7","identity":"u","role":"publish","kind":"","activities":[]}`), &decoded) == nil {
		t.Fatal(`"kind":"" is not a participant.updated kind`)
	}
}

func TestValidateWebhookDataKinds(t *testing.T) {
	event := func(eventType, data string) WebhookEvent { return WebhookEvent{Type: eventType, Data: []byte(data)} }
	joined := `{"session_id":"s","participant_id":"p_8","identity":"bot","role":"subscribe","node_id":"sfu-1"`
	for name, ok := range map[string]bool{
		joined + `}`:                 true,
		joined + `,"kind":"bot"}`:    true,
		joined + `,"kind":"human"}`:  true,
		joined + `,"kind":"agent"}`:  false,
		joined + `,"activities":[]}`: false,
	} {
		if got := ValidateWebhookData(event("participant.joined", name)) == nil; got != ok {
			t.Errorf("participant.joined %s: valid=%v", name, got)
		}
	}
	updated := `{"session_id":"s","participant_id":"p_8","identity":"bot","role":"subscribe","kind":`
	for name, ok := range map[string]bool{
		updated + `"bot","activities":["recording"]}`:             true,
		updated + `"human","activities":[]}`:                      true,
		updated + `"agent","activities":[]}`:                      false,
		updated + `"bot","activities":["singing"]}`:               false,
		updated + `"bot","activities":["assisting","assisting"]}`: false,
	} {
		if got := ValidateWebhookData(event("participant.updated", name)) == nil; got != ok {
			t.Errorf("participant.updated %s: valid=%v", name, got)
		}
	}
}

func TestOpusFmtpWHEPSlot(t *testing.T) {
	if OpusFmtpWHEPSlot != "minptime=10;useinbandfec=1;stereo=1" {
		t.Fatalf("slot: %q", OpusFmtpWHEPSlot)
	}
}
