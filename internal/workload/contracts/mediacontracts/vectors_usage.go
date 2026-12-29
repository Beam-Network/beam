package mediacontracts

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

func loadPlain(dir, name string, target any) error {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func (r *VectorReport) require(name string, count int) {
	if count == 0 {
		r.fail("%s: no vectors", name)
	}
}

func checkUsageV2(dir string, report *VectorReport) error {
	var file struct {
		NodeKey struct {
			Seed      string `json:"seed"`
			PublicKey string `json:"public_key"`
		} `json:"node_key"`
		Valid []struct {
			Name        string         `json:"name"`
			PayloadJSON string         `json:"payload_json"`
			Envelope    SignedEnvelope `json:"envelope"`
		} `json:"valid"`
		InvalidPayloads []struct {
			Name        string `json:"name"`
			PayloadJSON string `json:"payload_json"`
			Expect      string `json:"expect"`
			ExpectPath  string `json:"expect_path"`
		} `json:"invalid_payloads"`
		InvalidEnvelopes []struct {
			Name     string         `json:"name"`
			Envelope SignedEnvelope `json:"envelope"`
		} `json:"invalid_envelopes"`
	}
	if err := loadPlain(dir, "beam-media-usage-v2.json", &file); err != nil {
		return err
	}
	private := ed25519.NewKeyFromSeed(hexBytes(file.NodeKey.Seed))
	public, err := DecodeB64URL(file.NodeKey.PublicKey)
	if err != nil || !bytes.Equal(public, private.Public().(ed25519.PublicKey)) {
		report.fail("usage-v2 node key: public key does not match its seed")
	}
	report.require("usage-v2 valid", len(file.Valid))
	for _, vector := range file.Valid {
		report.count("usage-v2")
		if got := SignEnvelope(UsageReportV2Schema, []byte(vector.PayloadJSON), private); got != vector.Envelope {
			report.fail("usage-v2 valid/%s: envelope differs", vector.Name)
		}
		decoded, err := DecodeUsageReportV2(vector.Envelope, public)
		if err != nil {
			report.fail("usage-v2 valid/%s: %v", vector.Name, err)
			continue
		}
		if again, err := MarshalWire(decoded); err != nil || string(again) != vector.PayloadJSON {
			report.fail("usage-v2 valid/%s: re-encoding differs", vector.Name)
		}
	}
	report.require("usage-v2 invalid_payloads", len(file.InvalidPayloads))
	for _, vector := range file.InvalidPayloads {
		report.count("usage-v2")
		_, err := DecodeUsageReportV2(SignEnvelope(UsageReportV2Schema, []byte(vector.PayloadJSON), private), public)
		got, path := "payload_invalid", ""
		var issue *UsageIssue
		switch {
		case err == nil:
			got = "ok"
		case errors.Is(err, ErrUsageCarriesCredential):
			got = "payload_carries_credential"
		case errors.As(err, &issue):
			path = issue.Path
		}
		if got != vector.Expect || (vector.ExpectPath != "" && path != vector.ExpectPath) {
			report.fail("usage-v2 invalid/%s: got %s at %q, want %s at %q", vector.Name, got, path, vector.Expect, vector.ExpectPath)
		}
	}
	report.require("usage-v2 invalid_envelopes", len(file.InvalidEnvelopes))
	for _, vector := range file.InvalidEnvelopes {
		report.count("usage-v2")
		if _, err := DecodeUsageReportV2(vector.Envelope, public); !errors.Is(err, ErrEnvelope) {
			report.fail("usage-v2 invalid_envelopes/%s: got %v", vector.Name, err)
		}
	}
	return nil
}

func checkUsageDefinitions(dir string, report *VectorReport) error {
	var file struct {
		VideoClasses []struct {
			Width  int64  `json:"width"`
			Height int64  `json:"height"`
			Class  string `json:"class"`
		} `json:"video_classes"`
		SecondClasses []struct {
			Name  string      `json:"name"`
			Audio bool        `json:"audio"`
			Video []VideoSize `json:"video"`
			Class *string     `json:"class"`
		} `json:"second_classes"`
		Ladder           TranscodeLadder `json:"ladder"`
		RenditionClasses []struct {
			RenditionID string     `json:"rendition_id"`
			Resolution  *VideoSize `json:"resolution"`
			Class       *string    `json:"class"`
		} `json:"rendition_classes"`
		RTPPackets []struct {
			Name   string `json:"name"`
			Packet string `json:"packet"`
			Stream string `json:"stream"`
			Repeat bool   `json:"repeat"`
			Expect *struct {
				MediaBytes    int64 `json:"media_bytes"`
				OverheadBytes int64 `json:"overhead_bytes"`
			} `json:"expect"`
		} `json:"rtp_packets"`
		HourCuts []struct {
			Name     string          `json:"name"`
			Interval UsageInterval   `json:"interval"`
			Parts    []UsageInterval `json:"parts"`
		} `json:"hour_cuts"`
		Unions []struct {
			Name      string          `json:"name"`
			Intervals []UsageInterval `json:"intervals"`
			UnionMS   int64           `json:"union_ms"`
		} `json:"unions"`
		RTCIntervals []struct {
			Name      string          `json:"name"`
			ICE       []UsageInterval `json:"ice"`
			Sent      []UsageInterval `json:"sent"`
			Connected []UsageInterval `json:"connected"`
		} `json:"rtc_intervals"`
		HLSPlayers []struct {
			Name        string            `json:"name"`
			TargetMS    int64             `json:"target_ms"`
			Cuts        []int64           `json:"cuts"`
			Requests    []HLSRequest      `json:"requests"`
			Connections [][]UsageInterval `json:"connections"`
		} `json:"hls_players"`
		HLSClasses []struct {
			Name      string          `json:"name"`
			TargetMS  int64           `json:"target_ms"`
			Intervals []UsageInterval `json:"intervals"`
			Objects   []HLSObject     `json:"objects"`
			ClassMS   ClassAmounts    `json:"class_ms"`
		} `json:"hls_classes"`
	}
	if err := loadPlain(dir, "media-usage-definitions-v1.json", &file); err != nil {
		return err
	}
	text := func(class *string) string {
		if class == nil {
			return ""
		}
		return *class
	}
	for _, set := range []struct {
		name  string
		count int
	}{{"video_classes", len(file.VideoClasses)}, {"second_classes", len(file.SecondClasses)}, {"rendition_classes", len(file.RenditionClasses)}, {"rtp_packets", len(file.RTPPackets)},
		{"hour_cuts", len(file.HourCuts)}, {"unions", len(file.Unions)}, {"rtc_intervals", len(file.RTCIntervals)}, {"hls_players", len(file.HLSPlayers)}, {"hls_classes", len(file.HLSClasses)}} {
		report.require("usage-definitions "+set.name, set.count)
		report.Counts["usage-definitions"] += set.count
	}
	for _, vector := range file.VideoClasses {
		if got := VideoClass(vector.Width, vector.Height); got != vector.Class {
			report.fail("usage-definitions video_classes %dx%d: got %s, want %s", vector.Width, vector.Height, got, vector.Class)
		}
	}
	for _, vector := range file.SecondClasses {
		if got := SecondClass(vector.Audio, vector.Video); got != text(vector.Class) {
			report.fail("usage-definitions second_classes/%s: got %s", vector.Name, got)
		}
	}
	for _, vector := range file.RenditionClasses {
		if got := RenditionClass(&file.Ladder, vector.RenditionID, vector.Resolution); got != text(vector.Class) {
			report.fail("usage-definitions rendition_classes/%s: got %s", vector.RenditionID, got)
		}
	}
	for _, vector := range file.RTPPackets {
		media, overhead, ok := RTPPacketBytes(hexBytes(vector.Packet), vector.Stream, vector.Repeat)
		if ok != (vector.Expect != nil) || (ok && (media != vector.Expect.MediaBytes || overhead != vector.Expect.OverheadBytes)) {
			report.fail("usage-definitions rtp_packets/%s: got %d %d %v", vector.Name, media, overhead, ok)
		}
	}
	for _, vector := range file.HourCuts {
		if got := SplitAtHours(vector.Interval); !reflect.DeepEqual(got, vector.Parts) {
			report.fail("usage-definitions hour_cuts/%s: got %v", vector.Name, got)
		}
	}
	for _, vector := range file.Unions {
		if got := UnionMS(vector.Intervals); got != vector.UnionMS {
			report.fail("usage-definitions unions/%s: got %d, want %d", vector.Name, got, vector.UnionMS)
		}
	}
	for _, vector := range file.RTCIntervals {
		if got := RTCConnectedIntervals(vector.ICE, vector.Sent); !reflect.DeepEqual(got, vector.Connected) {
			report.fail("usage-definitions rtc_intervals/%s: got %v", vector.Name, got)
		}
	}
	for _, vector := range file.HLSPlayers {
		if got := HLSPlayerIntervals(vector.Requests, vector.TargetMS, vector.Cuts); !reflect.DeepEqual(got, vector.Connections) {
			report.fail("usage-definitions hls_players/%s: got %v", vector.Name, got)
		}
	}
	for _, vector := range file.HLSClasses {
		if got := HLSClassMS(vector.Intervals, vector.Objects, vector.TargetMS); got != vector.ClassMS {
			report.fail("usage-definitions hls_classes/%s: got %+v", vector.Name, got)
		}
	}
	return nil
}

func checkReceipts(dir string, report *VectorReport) error {
	type keyPair struct {
		KeyID     string `json:"kid"`
		Seed      string `json:"seed"`
		PublicKey string `json:"public_key"`
	}
	type grantContext struct {
		Session  string `json:"session"`
		Nonce    string `json:"nonce"`
		Identity string `json:"identity"`
		Role     string `json:"role"`
		Kind     string `json:"kind"`
		Now      *int64 `json:"now"`
	}
	var file struct {
		Keys struct {
			Grant  []keyPair `json:"grant"`
			Client keyPair   `json:"client"`
			Other  keyPair   `json:"other"`
		} `json:"keys"`
		Mint []struct {
			Name   string       `json:"name"`
			Claims ReceiptGrant `json:"claims"`
			Grant  string       `json:"grant"`
		} `json:"mint"`
		Context grantContext `json:"context"`
		Grants  []struct {
			Name    string          `json:"name"`
			Grant   string          `json:"grant"`
			Context json.RawMessage `json:"context"`
			Expect  string          `json:"expect"`
		} `json:"grants"`
		Binding ReceiptBinding `json:"binding"`
		Sign    []struct {
			Name         string  `json:"name"`
			Receipt      Receipt `json:"receipt"`
			SigningInput string  `json:"signing_input"`
			Value        string  `json:"value"`
		} `json:"sign"`
		Receipts []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Expect string `json:"expect"`
		} `json:"receipts"`
		Connections []struct {
			Name    string `json:"name"`
			StartMS int64  `json:"start_ms"`
			Steps   []struct {
				NowMS int64   `json:"now_ms"`
				Value *string `json:"value"`
				Node  struct {
					ConnectedMS int64 `json:"connected_ms"`
					MediaBytes  int64 `json:"media_bytes"`
				} `json:"node"`
				Expect  string  `json:"expect"`
				Refusal *string `json:"refusal"`
			} `json:"steps"`
		} `json:"connections"`
		ClientBytes []struct {
			Name       string           `json:"name"`
			Streams    []RTCStreamBytes `json:"streams"`
			MediaBytes int64            `json:"media_bytes"`
		} `json:"client_bytes"`
		WireErrors []struct {
			Code string `json:"code"`
			Wire string `json:"wire"`
		} `json:"wire_errors"`
		Peers []struct {
			Name  string  `json:"name"`
			Input string  `json:"input"`
			Peer  *string `json:"peer"`
		} `json:"peers"`
		ClientTotals []struct {
			Name     string `json:"name"`
			Readings []struct {
				Streams    []RTCStreamReading `json:"streams"`
				MediaBytes int64              `json:"media_bytes"`
			} `json:"readings"`
		} `json:"client_totals"`
	}
	if err := loadPlain(dir, "beam-media-receipt-v1.json", &file); err != nil {
		return err
	}
	signer := func(pair keyPair) ed25519.PrivateKey {
		key := ed25519.NewKeyFromSeed(hexBytes(pair.Seed))
		if B64URL(key.Public().(ed25519.PublicKey)) != pair.PublicKey {
			report.fail("receipt key %s: public key does not match its seed", pair.KeyID)
		}
		return key
	}
	grantKeys := map[string]ed25519.PrivateKey{}
	var publicKeys []ReceiptGrantKey
	for _, pair := range file.Keys.Grant {
		grantKeys[pair.KeyID] = signer(pair)
		publicKeys = append(publicKeys, ReceiptGrantKey{KeyID: pair.KeyID, PublicKey: pair.PublicKey})
	}
	client := signer(file.Keys.Client)
	signer(file.Keys.Other)
	report.require("receipt mint", len(file.Mint))
	for _, vector := range file.Mint {
		report.count("receipt")
		if got, err := MintReceiptGrant(vector.Claims, grantKeys[vector.Claims.KeyID]); err != nil || got != vector.Grant {
			report.fail("receipt mint/%s: differs (%v)", vector.Name, err)
		}
	}
	report.require("receipt grants", len(file.Grants))
	for _, vector := range file.Grants {
		report.count("receipt")
		context := file.Context
		if context.Now != nil {

			now := *context.Now
			context.Now = &now
		}
		if len(vector.Context) > 0 {
			if err := json.Unmarshal(vector.Context, &context); err != nil {
				return err
			}
		}
		now := int64(-1)
		if context.Now != nil {
			now = *context.Now
		}
		_, err := VerifyReceiptGrant(vector.Grant, ReceiptGrantContext{Keys: publicKeys, Session: context.Session, Nonce: context.Nonce, Identity: context.Identity,
			Role: context.Role, Kind: context.Kind, Now: now})
		if got := errorName(err); got != vector.Expect {
			report.fail("receipt grants/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}
	report.require("receipt sign", len(file.Sign))
	for _, vector := range file.Sign {
		report.count("receipt")
		input, err := ReceiptSigningInput(vector.Receipt)
		value, signErr := SignReceipt(vector.Receipt, client)
		if err != nil || signErr != nil || input != vector.SigningInput || value != vector.Value {
			report.fail("receipt sign/%s: differs", vector.Name)
		}
		if got, err := VerifyReceipt(vector.Value, file.Keys.Client.PublicKey, file.Binding); err != nil || got != vector.Receipt {
			report.fail("receipt sign/%s: does not verify: %v", vector.Name, err)
		}
	}
	report.require("receipt receipts", len(file.Receipts))
	for _, vector := range file.Receipts {
		report.count("receipt")
		_, err := VerifyReceipt(vector.Value, file.Keys.Client.PublicKey, file.Binding)
		if got := errorName(err); got != vector.Expect {
			report.fail("receipt receipts/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}
	report.require("receipt connections", len(file.Connections))
	for _, vector := range file.Connections {
		report.count("receipt")
		state := NewReceiptConnection(file.Binding, file.Keys.Client.PublicKey, vector.StartMS)
		for index, step := range vector.Steps {
			if step.Value != nil {
				duplicate, err := state.Accept(*step.Value, step.NowMS, step.Node.ConnectedMS, step.Node.MediaBytes)
				got := "accepted"
				switch {
				case err != nil:
					got = errorName(err)
				case duplicate:
					got = "duplicate"
				}
				if got != step.Expect {
					report.fail("receipt connections/%s step %d: got %s, want %s", vector.Name, index, got, step.Expect)
				}
			}
			refusal := ""
			if step.Refusal != nil {
				refusal = *step.Refusal
			}
			if got := state.Refusal(step.NowMS); got != refusal {
				report.fail("receipt connections/%s step %d: refusal %q, want %q", vector.Name, index, got, refusal)
			}
		}
	}
	report.require("receipt client_bytes", len(file.ClientBytes))
	for _, vector := range file.ClientBytes {
		report.count("receipt")
		if got := RTCClientMediaBytes(vector.Streams); got != vector.MediaBytes {
			report.fail("receipt client_bytes/%s: got %d, want %d", vector.Name, got, vector.MediaBytes)
		}
	}
	report.require("receipt wire_errors", len(file.WireErrors))
	for _, vector := range file.WireErrors {
		report.count("receipt")
		got := "unknown"
		for _, err := range []error{ErrReceiptMalformed, ErrReceiptConnection, ErrReceiptStale, ErrReceiptRateLimited, ErrReceiptSignature} {
			if err.Error() == vector.Code {
				got = ReceiptWireError(err)
			}
		}
		if got != vector.Wire {
			report.fail("receipt wire_errors/%s: got %s, want %s", vector.Code, got, vector.Wire)
		}
	}
	report.require("receipt peers", len(file.Peers))
	for _, vector := range file.Peers {
		report.count("receipt")
		peer, ok := ReceiptPeer(vector.Input)
		if ok != (vector.Peer != nil) || (ok && peer != *vector.Peer) {
			report.fail("receipt peers/%s: got %q (%v)", vector.Name, peer, ok)
		}
	}
	report.require("receipt client_totals", len(file.ClientTotals))
	for _, vector := range file.ClientTotals {
		report.count("receipt")
		var total RTCClientMediaTotal
		for index, reading := range vector.Readings {
			if got := total.Update(reading.Streams); got != reading.MediaBytes {
				report.fail("receipt client_totals/%s reading %d: got %d, want %d", vector.Name, index, got, reading.MediaBytes)
			}
		}
	}
	return nil
}

func errorName(err error) string {
	if err == nil {
		return "ok"
	}
	return strings.SplitN(err.Error(), ":", 2)[0]
}

func checkProofs(dir string, report *VectorReport) error {
	var file struct {
		RFC9180 struct {
			Info       string `json:"info"`
			Ephemeral  string `json:"ephemeral"`
			PrivateKey string `json:"private_key"`
			PublicKey  string `json:"public_key"`
			AAD        string `json:"aad"`
			Plaintext  string `json:"plaintext"`
			Sealed     string `json:"sealed"`
		} `json:"rfc9180"`
		SealKeys []struct {
			KeyID      string `json:"key_id"`
			PrivateKey string `json:"private_key"`
			PublicKey  string `json:"public_key"`
		} `json:"seal_keys"`
		Sealed []struct {
			Name      string       `json:"name"`
			Token     string       `json:"token"`
			Binding   ProofBinding `json:"binding"`
			Ephemeral string       `json:"ephemeral"`
			AAD       string       `json:"aad"`
			Proof     UsageProof   `json:"proof"`
		} `json:"sealed"`
		NotOpened []struct {
			Name    string       `json:"name"`
			Binding ProofBinding `json:"binding"`
			Proof   UsageProof   `json:"proof"`
		} `json:"not_opened"`
		Context struct {
			WorkloadID string            `json:"workload_id"`
			SessionID  string            `json:"session_id"`
			NodeID     string            `json:"node_id"`
			GrantKeys  []ReceiptGrantKey `json:"grant_keys"`
			Token      struct {
				Audience string        `json:"audience"`
				Project  string        `json:"project"`
				Keys     []TokenKey    `json:"keys"`
				Deny     TokenDenyList `json:"deny"`
			} `json:"token"`
		} `json:"context"`
		Proofs []struct {
			Name           string  `json:"name"`
			WorkloadID     *string `json:"workload_id"`
			ReportedBefore bool    `json:"reported_before"`
			Row            struct {
				ConnectionID string      `json:"connection_id"`
				TokenNonce   *string     `json:"token_nonce"`
				Identity     *string     `json:"identity"`
				Kind         *string     `json:"kind"`
				Transport    string      `json:"transport"`
				StartMS      int64       `json:"start_ms"`
				Proof        *UsageProof `json:"proof"`
			} `json:"row"`
			Expect    string           `json:"expect"`
			Admission *ProvenAdmission `json:"admission"`
		} `json:"proofs"`
		Covers []struct {
			Name      string        `json:"name"`
			Nonce     string        `json:"nonce"`
			Identity  string        `json:"identity"`
			IssuedAt  int64         `json:"iat"`
			Expires   int64         `json:"exp"`
			Transport string        `json:"transport"`
			StartMS   int64         `json:"start_ms"`
			Deny      TokenDenyList `json:"deny"`
			Covers    bool          `json:"covers"`
		} `json:"covers"`
	}
	if err := loadPlain(dir, "beam-media-proof-v1.json", &file); err != nil {
		return err
	}
	rfc := file.RFC9180
	report.count("proof")
	sealed, err := HPKESealDeterministic(hexBytes(rfc.Ephemeral), hexBytes(rfc.PublicKey), hexBytes(rfc.Info), hexBytes(rfc.AAD), hexBytes(rfc.Plaintext))
	if err != nil || !bytes.Equal(sealed, hexBytes(rfc.Sealed)) {
		report.fail("proof rfc9180: sealed value differs (%v)", err)
	}
	if opened, err := HPKEOpen(hexBytes(rfc.PrivateKey), hexBytes(rfc.Info), hexBytes(rfc.AAD), hexBytes(rfc.Sealed)); err != nil || !bytes.Equal(opened, hexBytes(rfc.Plaintext)) {
		report.fail("proof rfc9180: does not open (%v)", err)
	}
	private, public := map[string][]byte{}, map[string]string{}
	for _, pair := range file.SealKeys {
		key, err := ecdh.X25519().NewPrivateKey(hexBytes(pair.PrivateKey))
		if err != nil || B64URL(key.PublicKey().Bytes()) != pair.PublicKey {
			report.fail("proof seal key %s: public key does not match", pair.KeyID)
			continue
		}
		private[pair.KeyID], public[pair.KeyID] = key.Bytes(), pair.PublicKey
	}
	report.require("proof sealed", len(file.Sealed))
	for _, vector := range file.Sealed {
		report.count("proof")
		aad, err := SealedTokenAAD(vector.Binding)
		if err != nil || !bytes.Equal(aad, hexBytes(vector.AAD)) || vector.Proof.KeyID == nil {
			report.fail("proof sealed/%s: associated data differs", vector.Name)
			continue
		}
		keyID := *vector.Proof.KeyID
		got, err := SealTokenDeterministic(vector.Token, UsageSealKey{KeyID: keyID, PublicKey: public[keyID]}, vector.Binding, vector.Proof.VerifiedMS, hexBytes(vector.Ephemeral))
		if err != nil || !reflect.DeepEqual(got, vector.Proof) {
			report.fail("proof sealed/%s: proof differs (%v)", vector.Name, err)
		}
		if token, err := OpenSealedToken(vector.Proof, private[keyID], vector.Binding); err != nil || token != vector.Token {
			report.fail("proof sealed/%s: does not open (%v)", vector.Name, err)
		}
	}
	report.require("proof not_opened", len(file.NotOpened))
	for _, vector := range file.NotOpened {
		report.count("proof")
		if _, err := OpenSealedToken(vector.Proof, private["usk-1"], vector.Binding); err == nil {
			report.fail("proof not_opened/%s: opened", vector.Name)
		}
	}
	context := ProofContext{WorkloadID: file.Context.WorkloadID, SessionID: file.Context.SessionID, NodeID: file.Context.NodeID, SealKeys: private, GrantKeys: file.Context.GrantKeys,
		Token: TokenVerifyContext{Audience: file.Context.Token.Audience, Project: file.Context.Token.Project, Keys: file.Context.Token.Keys, Deny: file.Context.Token.Deny}}
	report.require("proof proofs", len(file.Proofs))
	for _, vector := range file.Proofs {
		report.count("proof")
		at := context
		at.ReportedBefore = vector.ReportedBefore
		if vector.WorkloadID != nil {
			at.WorkloadID = *vector.WorkloadID
		}
		admission, err := VerifyUsageProof(UsageConnectionV2{ConnectionID: vector.Row.ConnectionID, TokenNonce: vector.Row.TokenNonce, Identity: vector.Row.Identity,
			Kind: vector.Row.Kind, Transport: vector.Row.Transport, StartMS: vector.Row.StartMS, Proof: vector.Row.Proof}, at)
		if got := errorName(err); got != vector.Expect || (err == nil && (vector.Admission == nil || !reflect.DeepEqual(admission, *vector.Admission))) {
			report.fail("proof proofs/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}
	report.require("proof covers", len(file.Covers))
	for _, vector := range file.Covers {
		report.count("proof")
		if got := AdmissionCovers(ProvenAdmission{Nonce: vector.Nonce, Identity: vector.Identity, IssuedAt: vector.IssuedAt, Expires: vector.Expires},
			vector.Transport, vector.StartMS, vector.Deny); got != vector.Covers {
			report.fail("proof covers/%s: got %v", vector.Name, got)
		}
	}
	return nil
}

func checkPlaybackTags(dir string, report *VectorReport) error {
	var file struct {
		Secret string `json:"secret"`
		Tags   []struct {
			Nonce string `json:"nonce"`
			Tag   string `json:"tag"`
		} `json:"tags"`
		Requests []struct {
			Name   string   `json:"name"`
			Values []string `json:"values"`
			Tag    *string  `json:"tag"`
		} `json:"requests"`
		Playlists []struct {
			Name   string `json:"name"`
			Tag    string `json:"tag"`
			Body   string `json:"body"`
			Tagged string `json:"tagged"`
		} `json:"playlists"`
	}
	if err := loadPlain(dir, "media-playback-tag-v1.json", &file); err != nil {
		return err
	}
	report.require("playback-tag tags", len(file.Tags))
	for _, vector := range file.Tags {
		report.count("playback-tag")
		if got := PlaybackTag(hexBytes(file.Secret), vector.Nonce); got != vector.Tag {
			report.fail("playback-tag %s: got %s", vector.Nonce, got)
		}
	}
	report.require("playback-tag requests", len(file.Requests))
	for _, vector := range file.Requests {
		report.count("playback-tag")
		want := ""
		if vector.Tag != nil {
			want = *vector.Tag
		}
		if got := RequestPlaybackTag(vector.Values); got != want {
			report.fail("playback-tag requests/%s: got %q", vector.Name, got)
		}
	}
	report.require("playback-tag playlists", len(file.Playlists))
	for _, vector := range file.Playlists {
		report.count("playback-tag")
		if got := TagMediaPlaylist(vector.Body, vector.Tag); got != vector.Tagged {
			report.fail("playback-tag playlists/%s: differs", vector.Name)
		}
	}
	return nil
}
