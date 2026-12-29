package mediacontracts

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type VectorReport struct {
	Failures []string
	Counts   map[string]int
}

func (r *VectorReport) fail(format string, args ...any) {
	r.Failures = append(r.Failures, fmt.Sprintf(format, args...))
}
func (r *VectorReport) count(set string) { r.Counts[set]++ }

func (r *VectorReport) Summary() string {
	names := make([]string, 0, len(r.Counts))
	for name := range r.Counts {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := []string{}
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%d %s", r.Counts[name], name))
	}
	return strings.Join(parts, ", ")
}

func load(dir, name string, target any) error {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func CheckVectors(dir string) *VectorReport {
	report := &VectorReport{Counts: map[string]int{}}
	for _, failure := range checkVectorSums(dir) {
		report.fail("%s", failure)
	}
	runs := map[string]func(string, *VectorReport) error{
		"beam-media-token-v1.json": checkTokens,
		"media-topology-v1.json":   checkTopology,
		"beam-sframe-v1.json":      checkSFrame,
		"rfc9605-sframe.json":      checkRFC9605,
		"beam-media-usage-v1.json": func(dir string, r *VectorReport) error {
			return checkEnvelopes(dir, r, "beam-media-usage-v1.json", UsageReportSchema)
		},
		"beam-segment-manifest-v1.json": func(dir string, r *VectorReport) error {
			return checkEnvelopes(dir, r, "beam-segment-manifest-v1.json", SegmentManifestSchema)
		},
		"beam-webhook-v1.json":              checkWebhooks,
		"media-edge-name-v1.json":           checkEdgeNames,
		"media-wire-v1.json":                checkWire,
		"media-playback-credential-v1.json": checkCredentials,
		"beam-media-usage-v2.json":          checkUsageV2,
		"media-usage-definitions-v1.json":   checkUsageDefinitions,
		"beam-media-receipt-v1.json":        checkReceipts,
		"beam-media-proof-v1.json":          checkProofs,
		"media-playback-tag-v1.json":        checkPlaybackTags,
		"beam-media-record-v1.json":         checkRecord,
	}
	for name, run := range runs {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					report.fail("%s: malformed vector: %v", name, recovered)
				}
			}()
			if err := run(dir, report); err != nil {
				report.fail("%s: %v", name, err)
			}
		}()
	}
	return report
}

type tokenFile struct {
	Keys []struct {
		KID       string  `json:"kid"`
		Seed      string  `json:"seed"`
		PublicKey string  `json:"public_key"`
		MaxRole   *string `json:"max_role"`
	} `json:"keys"`
	Context map[string]any `json:"context"`
	Valid   []struct {
		Name       string         `json:"name"`
		SigningKID string         `json:"signing_kid"`
		Claims     map[string]any `json:"claims"`
		Mint       bool           `json:"mint"`
		Token      string         `json:"token"`
		Context    map[string]any `json:"context"`
		Authorize  []struct {
			Role   string  `json:"role"`
			Track  *string `json:"track"`
			Expect string  `json:"expect"`
		} `json:"authorize"`
	} `json:"valid"`
	Invalid []struct {
		Name    string         `json:"name"`
		Token   string         `json:"token"`
		Context map[string]any `json:"context"`
		Expect  string         `json:"expect"`
	} `json:"invalid"`
	Admission []struct {
		Name       string `json:"name"`
		Protection struct {
			Mode        string  `json:"mode"`
			KeyProvider *string `json:"key_provider"`
		} `json:"protection"`
		Identity string `json:"identity"`
		Expect   string `json:"expect"`
	} `json:"admission"`
	IngestGrant []struct {
		Name         string         `json:"name"`
		Token        string         `json:"token"`
		Context      map[string]any `json:"context"`
		StreamKeyIDs []string       `json:"stream_key_ids"`
		NodeID       string         `json:"node_id"`
		UsedNonces   []string       `json:"used_nonces"`
		NoncesMax    int            `json:"nonces_max"`
		Expect       string         `json:"expect"`
		StreamKeyID  *string        `json:"stream_key_id"`
		Mint         *struct {
			KID         string `json:"kid"`
			StreamKeyID string `json:"stream_key_id"`
			NodeID      string `json:"node_id"`
			IssuedAt    int64  `json:"iat"`
			Nonce       string `json:"nonce"`
		} `json:"mint"`
	} `json:"ingest_grant"`
	IngestGrantNonces *struct {
		Max   int `json:"max"`
		Steps []struct {
			Nonce  string `json:"nonce"`
			Exp    int64  `json:"exp"`
			Now    int64  `json:"now"`
			Expect string `json:"expect"`
		} `json:"steps"`
	} `json:"ingest_grant_nonces"`
}

func intValue(value any) int64 {
	number, _ := strconv.ParseInt(string(value.(json.Number)), 10, 64)
	return number
}

func tokenContext(file *tokenFile, override map[string]any) (TokenVerifyContext, error) {
	merged := map[string]any{}
	for key, value := range file.Context {
		merged[key] = value
	}
	for key, value := range override {
		merged[key] = value
	}
	context := TokenVerifyContext{Audience: merged["audience"].(string), Project: merged["project"].(string),
		Session: merged["session"].(string), Now: intValue(merged["now"])}
	byKID := map[string]TokenKey{}
	for _, key := range file.Keys {
		byKID[key.KID] = TokenKey{KeyID: key.KID, PublicKey: key.PublicKey, MaxRole: key.MaxRole}
	}
	for _, kid := range merged["keys"].([]any) {
		context.Keys = append(context.Keys, byKID[kid.(string)])
	}
	data, err := json.Marshal(merged["deny"])
	if err != nil {
		return context, err
	}
	return context, json.Unmarshal(data, &context.Deny)
}

func checkTokens(dir string, report *VectorReport) error {
	var file tokenFile
	if err := load(dir, "beam-media-token-v1.json", &file); err != nil {
		return err
	}
	seeds := map[string]ed25519.PrivateKey{}
	for _, key := range file.Keys {
		seedBytes, err := DecodeHex(key.Seed)
		if err != nil {
			return err
		}
		private := ed25519.NewKeyFromSeed(seedBytes)
		if B64URL(private.Public().(ed25519.PublicKey)) != key.PublicKey {
			report.fail("token key %s: public key does not match its seed", key.KID)
		}
		seeds[key.KID] = private
	}
	for _, vector := range file.Valid {
		report.count("token")
		context, err := tokenContext(&file, vector.Context)
		if err != nil {
			return err
		}
		claims, err := VerifyToken(vector.Token, context)
		if err != nil {
			report.fail("token valid/%s: verify: %v", vector.Name, err)
			continue
		}
		data, _ := json.Marshal(claims)
		var got map[string]any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		_ = decoder.Decode(&got)
		if !reflect.DeepEqual(normalize(got), normalize(vector.Claims)) {
			report.fail("token valid/%s: claims differ: got %v", vector.Name, got)
		}
		if vector.Mint {
			var typed TokenClaims
			data, _ := json.Marshal(vector.Claims)
			if err := json.Unmarshal(data, &typed); err != nil {
				return err
			}
			minted, err := MintToken(typed, seeds[vector.SigningKID])
			if err != nil || minted != vector.Token {
				report.fail("token valid/%s: minted token differs (%v)", vector.Name, err)
			}
		}
		for _, step := range vector.Authorize {
			track := ""
			if step.Track != nil {
				track = *step.Track
			}
			got := "ok"
			if err := AuthorizeToken(claims, step.Role, track); err != nil {
				got = TokenErrorCode(err)
			}
			if got != step.Expect {
				report.fail("token valid/%s: authorize %s %s: got %s, want %s", vector.Name, step.Role, track, got, step.Expect)
			}
		}
	}
	for _, vector := range file.Invalid {
		report.count("token")
		context, err := tokenContext(&file, vector.Context)
		if err != nil {
			return err
		}
		_, err = VerifyToken(vector.Token, context)
		if got := TokenErrorCode(err); got != vector.Expect {
			report.fail("token invalid/%s: got %q, want %q", vector.Name, got, vector.Expect)
		}
	}
	if len(file.Admission) == 0 {
		report.fail("token admission: no vectors")
	}
	for _, vector := range file.Admission {
		report.count("token")
		got := "ok"
		if MembersOnlyRefused(vector.Protection.Mode, vector.Protection.KeyProvider, vector.Identity) {
			got = E2EEMembersOnly
		}
		if got != vector.Expect {
			report.fail("token admission/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}

	if len(file.IngestGrant) == 0 {
		report.fail("token ingest_grant: no vectors")
	}
	for _, vector := range file.IngestGrant {
		report.count("token")
		context, err := tokenContext(&file, vector.Context)
		if err != nil {
			return err
		}
		if vector.Mint != nil {
			claims := IngestGrantClaims(context.Audience, vector.Mint.KID, context.Project, context.Session, vector.Mint.StreamKeyID,
				vector.Mint.NodeID, vector.Mint.IssuedAt, vector.Mint.Nonce)
			minted, err := MintToken(claims, seeds[vector.Mint.KID])
			if err != nil || minted != vector.Token {
				report.fail("token ingest_grant/%s: minted grant differs (%v)", vector.Name, err)
			}
		}
		nonces := NewIngestGrantNonces(vector.NoncesMax)
		for _, used := range vector.UsedNonces {
			nonces.Use(used, context.Now+3600, context.Now)
		}
		got := "ok"
		_, keyID, err := NewTokenVerifier(context).VerifyIngestGrant(vector.Token, context.Now,
			IngestGrantNode{StreamKeyIDs: vector.StreamKeyIDs, NodeID: vector.NodeID, Nonces: nonces})
		if err != nil {
			got = TokenErrorCode(err)
		}
		if got != vector.Expect || (got == "ok" && (vector.StreamKeyID == nil || keyID != *vector.StreamKeyID)) {
			report.fail("token ingest_grant/%s: got %s %s, want %s", vector.Name, got, keyID, vector.Expect)
		}
	}
	if file.IngestGrantNonces == nil || len(file.IngestGrantNonces.Steps) == 0 {
		report.fail("token ingest_grant_nonces: no vectors")
	} else {
		nonces := NewIngestGrantNonces(file.IngestGrantNonces.Max)
		for index, step := range file.IngestGrantNonces.Steps {
			report.count("token")
			if got := nonces.Use(step.Nonce, step.Exp, step.Now); got != step.Expect {
				report.fail("token ingest_grant_nonces step %d: got %s, want %s", index, got, step.Expect)
			}
		}
	}
	return nil
}

func normalize(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, item := range typed {
			out[key] = normalize(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = normalize(item)
		}
		return out
	case json.Number:
		number, _ := strconv.ParseFloat(string(typed), 64)
		return number
	default:
		return value
	}
}

func checkTopology(dir string, report *VectorReport) error {
	var file struct {
		Valid []struct {
			Name     string `json:"name"`
			Topology any    `json:"topology"`
		} `json:"valid"`
		Invalid []struct {
			Name       string `json:"name"`
			Topology   any    `json:"topology"`
			ExpectPath string `json:"expect_path"`
		} `json:"invalid"`
		Ladders []struct {
			Name            string          `json:"name"`
			Ladder          TranscodeLadder `json:"ladder"`
			NeedsEncoder    bool            `json:"needs_encoder"`
			CPULadder       bool            `json:"cpu_ladder"`
			EncoderSessions int             `json:"encoder_sessions"`
		} `json:"ladders"`
	}
	if err := load(dir, "media-topology-v1.json", &file); err != nil {
		return err
	}
	for _, vector := range file.Valid {
		report.count("topology")
		if _, err := ValidateTopology(vector.Topology); err != nil {
			report.fail("topology valid/%s: %v", vector.Name, err)
		}
	}
	for _, vector := range file.Invalid {
		report.count("topology")
		_, err := ValidateTopology(vector.Topology)
		var issue *TopologyIssue
		if !errors.As(err, &issue) {
			report.fail("topology invalid/%s: accepted (want %q)", vector.Name, vector.ExpectPath)
			continue
		}
		if issue.Path != vector.ExpectPath {
			report.fail("topology invalid/%s: first issue at %q (%s), want %q", vector.Name, issue.Path, issue.Message, vector.ExpectPath)
		}
	}
	for _, vector := range file.Ladders {
		report.count("topology")
		if err := ValidateLadder(vector.Ladder); err != nil {
			report.fail("topology ladder/%s: %v", vector.Name, err)
			continue
		}
		needs, cpu, sessions := LadderNeedsEncoder(&vector.Ladder), IsCPULadder(&vector.Ladder), LadderEncoderSessions(&vector.Ladder)
		if needs != vector.NeedsEncoder || cpu != vector.CPULadder || sessions != vector.EncoderSessions {
			report.fail("topology ladder/%s: needs_encoder %t, cpu_ladder %t, encoder_sessions %d; want %t, %t, %d",
				vector.Name, needs, cpu, sessions, vector.NeedsEncoder, vector.CPULadder, vector.EncoderSessions)
		}
	}
	return nil
}

func hexU64(value uint64) string { return fmt.Sprintf("%016x", value) }

func parseU64(value string) uint64 {
	number, err := strconv.ParseUint(value, 16, 64)
	if err != nil || len(value) != 16 {
		panic("bad u64 " + value)
	}
	return number
}

func hexBytes(value string) []byte {
	decoded, err := DecodeHex(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

func sframeErrorCode(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrSFrameAuthentication):
		return "authentication_failed"
	case errors.Is(err, ErrSFrameNoKey):
		return "no_key"
	case errors.Is(err, ErrSFrameHeader):
		return "header_invalid"
	case errors.Is(err, ErrSFrameFrame), errors.Is(err, ErrSFrameCodec):
		return "frame_invalid"
	case errors.Is(err, ErrSFrameReplay):
		return "replay"
	case errors.Is(err, ErrSFrameKIDLimit):
		return "kid_limit"
	default:
		return err.Error()
	}
}

func checkSFrame(dir string, report *VectorReport) error {
	var file struct {
		Kids []struct {
			SenderSlot  uint16 `json:"sender_slot"`
			Instance    uint32 `json:"instance"`
			SenderIndex uint16 `json:"sender_index"`
			Epoch       uint64 `json:"epoch"`
			KID         string `json:"kid"`
			Header      string `json:"header_ctr_0"`
		} `json:"kids"`
		RawDerivations []map[string]string `json:"derivations"`
		Frames         []struct {
			Name      string  `json:"name"`
			Codec     *string `json:"codec"`
			BaseKey   string  `json:"base_key"`
			KID       string  `json:"kid"`
			CTR       string  `json:"ctr"`
			Metadata  string  `json:"metadata"`
			Plaintext string  `json:"plaintext"`
			Protected string  `json:"protected"`
		} `json:"frames"`
		Failures []struct {
			Name      string  `json:"name"`
			Codec     *string `json:"codec"`
			BaseKey   string  `json:"base_key"`
			KeyKID    string  `json:"key_kid"`
			Metadata  string  `json:"metadata"`
			Protected string  `json:"protected"`
			Expect    string  `json:"expect"`
		} `json:"failures"`
		Exporters []struct {
			Name           string `json:"name"`
			ExporterSecret string `json:"exporter_secret"`
			Label          string `json:"label"`
			Context        string `json:"context"`
			Length         int    `json:"length"`
			Output         string `json:"output"`
		} `json:"mls_exporter"`
		CustomerKeys []struct {
			MasterSecret string `json:"master_secret"`
			SessionID    string `json:"session_id"`
			Epoch        uint64 `json:"epoch"`
			BaseKey      string `json:"base_key"`
		} `json:"customer_keys"`
		SenderSequences []struct {
			Name        string   `json:"name"`
			Codec       string   `json:"codec"`
			SenderIndex uint16   `json:"sender_index"`
			SenderSlot  uint16   `json:"sender_slot"`
			Instance    uint32   `json:"instance"`
			Epochs      []uint64 `json:"epochs"`
			BaseKeys    []string `json:"base_keys"`
			Frames      []string `json:"frames"`
			Protected   []string `json:"protected"`
		} `json:"sender_sequences"`
		Replay []struct {
			Name    string `json:"name"`
			Codec   string `json:"codec"`
			Epoch   uint64 `json:"epoch"`
			BaseKey string `json:"base_key"`
			Steps   []struct {
				Install *struct {
					Epoch   uint64 `json:"epoch"`
					BaseKey string `json:"base_key"`
				} `json:"install"`
				Protected string `json:"protected"`
				Expect    string `json:"expect"`
			} `json:"steps"`
		} `json:"replay"`
		ReceiverLimits []struct {
			Name          string `json:"name"`
			Codec         string `json:"codec"`
			MaxKIDs       int    `json:"max_kids"`
			MaxTombstones int    `json:"max_tombstones"`
			Epoch         uint64 `json:"epoch"`
			BaseKey       string `json:"base_key"`
			Steps         []struct {
				Install *struct {
					Epoch   uint64 `json:"epoch"`
					BaseKey string `json:"base_key"`
				} `json:"install"`
				Remove         *uint64 `json:"remove"`
				KIDCount       *int    `json:"kid_count"`
				TombstoneCount *int    `json:"tombstone_count"`
				Protected      string  `json:"protected"`
				Expect         string  `json:"expect"`
			} `json:"steps"`
		} `json:"receiver_limits"`
		Reconnect []struct {
			Name      string `json:"name"`
			SessionID string `json:"session_id"`
			Codec     string `json:"codec"`
			Epoch     uint64 `json:"epoch"`
			BaseKey   string `json:"base_key"`
			Steps     []struct {
				Install *struct {
					Epoch   uint64 `json:"epoch"`
					BaseKey string `json:"base_key"`
				} `json:"install"`
				Remove    *uint64 `json:"remove"`
				Reconnect *[]struct {
					Epoch   uint64 `json:"epoch"`
					BaseKey string `json:"base_key"`
				} `json:"reconnect"`
				Protected string `json:"protected"`
				Expect    string `json:"expect"`
			} `json:"steps"`
		} `json:"reconnect"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "beam-sframe-v1.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	for _, vector := range file.Kids {
		report.count("sframe")
		kid := SFrameKID(vector.SenderSlot, vector.Instance, vector.SenderIndex, vector.Epoch)
		if hexU64(kid) != vector.KID || hex.EncodeToString(EncodeSFrameHeader(kid, 0)) != vector.Header {
			report.fail("sframe kid %s: composed %s", vector.KID, hexU64(kid))
		}
		slot, instance, index, epoch := SplitSFrameKID(kid)
		if slot != vector.SenderSlot || instance != vector.Instance || index != vector.SenderIndex || uint64(epoch) != vector.Epoch&0xff {
			report.fail("sframe kid %s: split differs", vector.KID)
		}
	}
	for _, vector := range file.RawDerivations {
		report.count("sframe")
		key, salt := DeriveSFrameKeySalt(parseU64(vector["kid"]), hexBytes(vector["base_key"]))
		if hex.EncodeToString(key) != vector["sframe_key"] || hex.EncodeToString(salt) != vector["sframe_salt"] {
			report.fail("sframe derivation %s differs", vector["kid"])
		}
	}
	for _, vector := range file.Frames {
		report.count("sframe")
		baseKey, kid, ctr := hexBytes(vector.BaseKey), parseU64(vector.KID), parseU64(vector.CTR)
		var protected []byte
		var err error
		if vector.Codec == nil {
			protected, err = SFrameEncrypt(baseKey, kid, ctr, hexBytes(vector.Metadata), hexBytes(vector.Plaintext))
		} else {
			protected, err = SFrameProtectFrame(*vector.Codec, baseKey, kid, ctr, hexBytes(vector.Plaintext))
		}
		if err != nil || hex.EncodeToString(protected) != vector.Protected {
			report.fail("sframe frame/%s: protect differs (%v)", vector.Name, err)
		}
		keys := func(candidate uint64) []byte {
			if candidate == kid {
				return baseKey
			}
			return nil
		}
		var plaintext []byte
		if vector.Codec == nil {
			plaintext, _, _, err = SFrameDecrypt(keys, hexBytes(vector.Metadata), hexBytes(vector.Protected))
		} else {
			plaintext, _, _, err = SFrameUnprotectFrame(*vector.Codec, keys, hexBytes(vector.Protected))
		}
		if err != nil || hex.EncodeToString(plaintext) != vector.Plaintext {
			report.fail("sframe frame/%s: unprotect differs (%v)", vector.Name, err)
		}
	}
	for _, vector := range file.Failures {
		report.count("sframe")
		baseKey, keyKID := hexBytes(vector.BaseKey), parseU64(vector.KeyKID)
		keys := func(candidate uint64) []byte {
			if candidate == keyKID {
				return baseKey
			}
			return nil
		}
		var err error
		if vector.Codec == nil {
			_, _, _, err = SFrameDecrypt(keys, hexBytes(vector.Metadata), hexBytes(vector.Protected))
		} else {
			_, _, _, err = SFrameUnprotectFrame(*vector.Codec, keys, hexBytes(vector.Protected))
		}
		if got := sframeErrorCode(err); got != vector.Expect {
			report.fail("sframe failure/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}
	for _, vector := range file.Exporters {
		report.count("sframe")
		got, err := MLSExporter(hexBytes(vector.ExporterSecret), hexBytes(vector.Label), hexBytes(vector.Context), vector.Length)
		if err != nil || hex.EncodeToString(got) != vector.Output {
			report.fail("sframe mls_exporter/%s differs", vector.Name)
		}
	}
	for _, vector := range file.CustomerKeys {
		report.count("sframe")
		got := DeriveCustomerBaseKey(hexBytes(vector.MasterSecret), vector.SessionID, vector.Epoch)
		if hex.EncodeToString(got) != vector.BaseKey {
			report.fail("sframe customer key epoch %d differs", vector.Epoch)
		}
	}
	for _, vector := range file.SenderSequences {
		report.count("sframe")
		sender := NewSFrameSender(vector.Codec, vector.SenderIndex, vector.SenderSlot, vector.Instance)
		receiver := NewSFrameReceiver(vector.Codec)
		for index := range vector.Frames {
			baseKey := hexBytes(vector.BaseKeys[index])
			protected, err := sender.Protect(vector.Epochs[index], baseKey, hexBytes(vector.Frames[index]))
			if err != nil || hex.EncodeToString(protected) != vector.Protected[index] {
				report.fail("sframe sender/%s frame %d: protect differs (%v)", vector.Name, index, err)
			}
			receiver.SetEpoch(vector.Epochs[index], baseKey)
			frame, _, _, err := receiver.Unprotect(hexBytes(vector.Protected[index]))
			if err != nil || hex.EncodeToString(frame) != vector.Frames[index] {
				report.fail("sframe sender/%s frame %d: receive failed (%v)", vector.Name, index, err)
			}
		}
	}
	{

		report.count("sframe")
		sender := NewSFrameSender(SFrameCodecOpus, 1, 1, 7)
		key := hexBytes("8f3c1a5e9b2d4f6071829304a5b6c7d8")
		results := make(chan uint64, 8)
		var group sync.WaitGroup
		for index := 0; index < 8; index++ {
			group.Add(1)
			go func() {
				defer group.Done()
				protected, err := sender.Protect(9, key, []byte{1, 2, 3})
				if err != nil {
					results <- ^uint64(0)
					return
				}
				_, ctr, _, _ := DecodeSFrameHeader(protected)
				results <- ctr
			}()
		}
		group.Wait()
		close(results)
		seen := map[uint64]bool{}
		for ctr := range results {
			seen[ctr] = true
		}
		if len(seen) != 8 {
			report.fail("sframe concurrent sender: 8 frames used %d distinct counters", len(seen))
		}
	}
	for _, vector := range file.Replay {
		report.count("sframe")
		receiver := NewSFrameReceiver(vector.Codec)
		receiver.SetEpoch(vector.Epoch, hexBytes(vector.BaseKey))
		for index, step := range vector.Steps {
			if step.Install != nil {
				receiver.SetEpoch(step.Install.Epoch, hexBytes(step.Install.BaseKey))
				continue
			}
			_, _, _, err := receiver.Unprotect(hexBytes(step.Protected))
			got := sframeErrorCode(err)
			if errors.Is(err, ErrSFrameReplay) {
				got = "replay"
			}
			if got != step.Expect {
				report.fail("sframe replay/%s step %d: got %s, want %s", vector.Name, index, got, step.Expect)
			}
		}
	}
	if len(file.ReceiverLimits) == 0 {
		report.fail("sframe receiver_limits: no vectors")
	}
	defaults := false
	for _, vector := range file.ReceiverLimits {
		defaults = defaults || (vector.MaxKIDs == SFrameReceiverMaxKIDs && vector.MaxTombstones == SFrameReceiverMaxTombstones)
	}
	if !defaults {
		report.fail("sframe receiver_limits: no case at the contract bounds (%d KIDs, %d tombstones)", SFrameReceiverMaxKIDs, SFrameReceiverMaxTombstones)
	}
	for _, vector := range file.ReceiverLimits {
		report.count("sframe")
		receiver := NewSFrameReceiver(vector.Codec)
		receiver.MaxKIDs, receiver.MaxTombstones = vector.MaxKIDs, vector.MaxTombstones
		receiver.SetEpoch(vector.Epoch, hexBytes(vector.BaseKey))
		for index, step := range vector.Steps {
			switch {
			case step.Install != nil:
				receiver.SetEpoch(step.Install.Epoch, hexBytes(step.Install.BaseKey))
			case step.Remove != nil:
				receiver.RemoveEpoch(*step.Remove)
			case step.KIDCount != nil:
				if got := receiver.KIDCount(); got != *step.KIDCount {
					report.fail("sframe receiver_limits/%s step %d: %d KIDs held, want %d", vector.Name, index, got, *step.KIDCount)
				}
			case step.TombstoneCount != nil:
				if got := receiver.TombstoneCount(); got != *step.TombstoneCount {
					report.fail("sframe receiver_limits/%s step %d: %d tombstones held, want %d", vector.Name, index, got, *step.TombstoneCount)
				}
			default:
				_, _, _, err := receiver.Unprotect(hexBytes(step.Protected))
				if got := sframeErrorCode(err); got != step.Expect {
					report.fail("sframe receiver_limits/%s step %d: got %s, want %s", vector.Name, index, got, step.Expect)
				}
			}
		}
	}

	if len(file.Reconnect) == 0 {
		report.fail("sframe reconnect: no vectors")
	}
	for _, vector := range file.Reconnect {
		report.count("sframe")
		session := NewSFrameSessionReceivers(vector.SessionID, 0, 0)
		session.SetEpoch(vector.Epoch, hexBytes(vector.BaseKey))
		slot := session.Receiver(vector.Codec)
		if slot == nil {
			report.fail("sframe reconnect/%s: no receiver for codec %s", vector.Name, vector.Codec)
			continue
		}
		for index, step := range vector.Steps {
			switch {
			case step.Install != nil:
				session.SetEpoch(step.Install.Epoch, hexBytes(step.Install.BaseKey))
			case step.Remove != nil:
				session.RemoveEpoch(*step.Remove)
			case step.Reconnect != nil:
				next := session.Receiver(vector.Codec)
				if next != slot {
					report.fail("sframe reconnect/%s step %d: the new connection got another receiver", vector.Name, index)
				}
				slot = next
				for _, install := range *step.Reconnect {
					session.SetEpoch(install.Epoch, hexBytes(install.BaseKey))
				}
			default:
				_, _, _, err := slot.Unprotect(hexBytes(step.Protected))
				if got := sframeErrorCode(err); got != step.Expect {
					report.fail("sframe reconnect/%s step %d: got %s, want %s", vector.Name, index, got, step.Expect)
				}
			}
		}
	}
	return nil
}

func checkRFC9605(dir string, report *VectorReport) error {
	var file struct {
		Headers []struct {
			KID    string `json:"kid"`
			CTR    string `json:"ctr"`
			Header string `json:"header"`
		} `json:"headers"`
		Encryption []map[string]any `json:"encryption"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "rfc9605-sframe.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	for _, vector := range file.Headers {
		report.count("rfc9605")
		kid, ctr := parseU64(vector.KID), parseU64(vector.CTR)
		if hex.EncodeToString(EncodeSFrameHeader(kid, ctr)) != vector.Header {
			report.fail("rfc9605 header %s/%s: encode differs", vector.KID, vector.CTR)
		}
		gotKID, gotCTR, length, err := DecodeSFrameHeader(hexBytes(vector.Header))
		if err != nil || gotKID != kid || gotCTR != ctr || length*2 != len(vector.Header) {
			report.fail("rfc9605 header %s: decode differs", vector.Header)
		}
	}
	for _, vector := range file.Encryption {
		report.count("rfc9605")
		text := func(key string) string { return vector[key].(string) }
		kid, ctr := parseU64(text("kid")), parseU64(text("ctr"))
		key, salt := DeriveSFrameKeySalt(kid, hexBytes(text("base_key")))
		if hex.EncodeToString(key) != text("sframe_key") || hex.EncodeToString(salt) != text("sframe_salt") {
			report.fail("rfc9605 encryption: key or salt differs")
		}
		got, err := SFrameEncrypt(hexBytes(text("base_key")), kid, ctr, hexBytes(text("metadata")), hexBytes(text("plaintext")))
		if err != nil || hex.EncodeToString(got) != text("ciphertext") {
			report.fail("rfc9605 encryption: ciphertext differs")
		}
	}
	return nil
}

func checkEnvelopes(dir string, report *VectorReport, name, schema string) error {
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
		Invalid []struct {
			Name     string         `json:"name"`
			Envelope SignedEnvelope `json:"envelope"`
		} `json:"invalid"`
		Segments []struct {
			URI    string `json:"uri"`
			Body   string `json:"body"`
			Expect bool   `json:"expect"`
		} `json:"segments"`
		Verify []struct {
			Name        string `json:"name"`
			Manifest    string `json:"manifest"`
			SessionID   string `json:"session_id"`
			RenditionID string `json:"rendition_id"`
			NodeID      string `json:"node_id"`
			MinSequence int64  `json:"min_sequence"`
			Page        *int64 `json:"page"`
			Expect      string `json:"expect"`
		} `json:"verify"`
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	set := strings.TrimSuffix(name, ".json")
	private := ed25519.NewKeyFromSeed(hexBytes(file.NodeKey.Seed))
	public, _ := DecodeB64URL(file.NodeKey.PublicKey)
	if !bytes.Equal(public, private.Public().(ed25519.PublicKey)) {
		report.fail("%s: node key does not match its seed", set)
	}
	for _, vector := range file.Valid {
		report.count(set)
		if signed := SignEnvelope(schema, []byte(vector.PayloadJSON), private); signed != vector.Envelope {
			report.fail("%s valid/%s: signed envelope differs", set, vector.Name)
		}
		payload, err := OpenEnvelope(vector.Envelope, schema, public)
		if err != nil || string(payload) != vector.PayloadJSON {
			report.fail("%s valid/%s: open failed (%v)", set, vector.Name, err)
		}
		var err2 error
		if schema == UsageReportSchema {
			_, err2 = DecodeUsageReport(vector.Envelope, public)
		} else {
			_, err2 = DecodeSegmentManifest(vector.Envelope, public)
		}
		if err2 != nil {
			report.fail("%s valid/%s: decode: %v", set, vector.Name, err2)
		}
	}
	for _, vector := range file.Invalid {
		report.count(set)
		var err error
		if schema == UsageReportSchema {
			_, err = DecodeUsageReport(vector.Envelope, public)
		} else {
			_, err = DecodeSegmentManifest(vector.Envelope, public)
		}
		if err == nil {
			report.fail("%s invalid/%s: accepted", set, vector.Name)
		}
	}
	envelopes := map[string]SignedEnvelope{}
	for _, vector := range file.Valid {
		envelopes[vector.Name] = vector.Envelope
	}
	for _, vector := range file.Verify {
		report.count(set)
		_, err := VerifySegmentManifest(envelopes[vector.Manifest], public, ManifestExpectation{SessionID: vector.SessionID,
			RenditionID: vector.RenditionID, NodeID: vector.NodeID, MinSequence: vector.MinSequence, Page: vector.Page})
		got := "ok"
		switch {
		case errors.Is(err, ErrManifestMismatch):
			got = "manifest_mismatch"
		case errors.Is(err, ErrManifestStale):
			got = "manifest_stale"
		case err != nil:
			got = "envelope_invalid"
		}
		if got != vector.Expect {
			report.fail("%s verify/%s: got %s, want %s", set, vector.Name, got, vector.Expect)
		}
	}
	if len(file.Segments) > 0 {
		manifest, err := DecodeSegmentManifest(file.Valid[0].Envelope, public)
		if err != nil {
			return err
		}
		for _, vector := range file.Segments {
			report.count(set)
			if got := CheckSegment(manifest, vector.URI, hexBytes(vector.Body)); got != vector.Expect {
				report.fail("%s segment %s: got %v, want %v", set, vector.URI, got, vector.Expect)
			}
		}
	}
	return nil
}

func checkWebhooks(dir string, report *VectorReport) error {
	var file struct {
		Valid []struct {
			Name, Secret, ID, Timestamp, Body, Signature string
			SignatureHeader                              string `json:"signature_header"`
			Now                                          int64
		} `json:"valid"`
		Invalid []struct {
			Name, Secret, ID, Timestamp, Body string
			SignatureHeader                   string `json:"signature_header"`
			Now                               int64
			Expect                            string
		} `json:"invalid"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "beam-webhook-v1.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	code := func(err error) string {
		switch {
		case err == nil:
			return "ok"
		case errors.Is(err, ErrWebhookSignature):
			return "signature"
		case errors.Is(err, ErrWebhookTimestamp):
			return "timestamp"
		case errors.Is(err, ErrWebhookSecret):
			return "secret"
		}
		return err.Error()
	}
	for _, vector := range file.Valid {
		report.count("webhook")
		timestamp, _ := strconv.ParseInt(vector.Timestamp, 10, 64)
		signature, err := SignWebhook(vector.Secret, vector.ID, timestamp, []byte(vector.Body))
		if err != nil || signature != vector.Signature {
			report.fail("webhook valid/%s: signature differs", vector.Name)
		}
		if err := VerifyWebhook(vector.Secret, vector.ID, vector.Timestamp, vector.SignatureHeader, []byte(vector.Body), vector.Now); err != nil {
			report.fail("webhook valid/%s: %v", vector.Name, err)
		}

		var event WebhookEvent
		if err := UnmarshalStrict([]byte(vector.Body), &event); err != nil || event.ID != vector.ID || ValidateWebhookData(event) != nil {
			report.fail("webhook valid/%s: body is not a webhook body of its id", vector.Name)
		}
	}
	for _, vector := range file.Invalid {
		report.count("webhook")
		err := VerifyWebhook(vector.Secret, vector.ID, vector.Timestamp, vector.SignatureHeader, []byte(vector.Body), vector.Now)
		if got := code(err); got != vector.Expect {
			report.fail("webhook invalid/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}
	return nil
}

func checkEdgeNames(dir string, report *VectorReport) error {
	var file struct {
		Valid []struct {
			WorkerID string `json:"worker_id"`
			Domain   string `json:"domain"`
			Label    string `json:"label"`
			Hostname string `json:"hostname"`
		} `json:"valid"`
		Invalid []struct {
			WorkerID string `json:"worker_id"`
			Domain   string `json:"domain"`
		} `json:"invalid"`
		ChannelIngest []struct {
			ChannelID string            `json:"channel_id"`
			Domain    string            `json:"domain"`
			Key       *string           `json:"key"`
			Hostname  *string           `json:"hostname"`
			URLs      ChannelIngestURLs `json:"urls"`
		} `json:"channel_ingest"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "media-edge-name-v1.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	for _, vector := range file.Valid {
		report.count("edge-name")
		host, err := EdgeHostname(vector.WorkerID, vector.Domain)
		if EdgeLabel(vector.WorkerID) != vector.Label || err != nil || host != vector.Hostname {
			report.fail("edge-name %s: got %s (%v)", vector.WorkerID, host, err)
		}
	}
	for _, vector := range file.Invalid {
		report.count("edge-name")
		if _, err := EdgeHostname(vector.WorkerID, vector.Domain); err == nil {
			report.fail("edge-name invalid domain %s accepted", vector.Domain)
		}
	}

	if len(file.ChannelIngest) == 0 {
		report.fail("edge-name channel_ingest: no vectors")
	}
	for _, vector := range file.ChannelIngest {
		report.count("edge-name")
		host, err := ChannelIngestHostname(vector.ChannelID, vector.Domain)
		urls, urlErr := ChannelIngestURLsFor(vector.ChannelID, vector.Domain, vector.Key)
		if vector.Hostname == nil {
			if err == nil || urlErr == nil {
				report.fail("edge-name channel_ingest %s/%s accepted", vector.ChannelID, vector.Domain)
			}
			continue
		}
		if err != nil || urlErr != nil || host != *vector.Hostname || urls != vector.URLs {
			report.fail("edge-name channel_ingest %s: got %s %+v (%v)", vector.ChannelID, host, urls, err)
		}
	}
	return nil
}

var wireTypes = map[string]func() any{
	"join_request": func() any { return &JoinRequest{} }, "join_response": func() any { return &JoinResponse{} },
	"node_runtime": func() any { return &NodeRuntime{} }, "ice_response": func() any { return &ICEResponse{} },
	"capacity_report": func() any { return &CapacityReport{} }, "qoe_beacon": func() any { return &QoEBeacon{} },
	"media_keys": func() any { return &MediaKeys{} }, "clearkey_request": func() any { return &ClearKeyRequest{} },
	"clearkey_response": func() any { return &ClearKeyResponse{} }, "cert_result": func() any { return &CertResult{} },
	"client_command": func() any { return &SubscribeCommand{} }, "session_event": func() any { return &SessionEvent{} },
	"webhook_body": func() any { return &WebhookEvent{} }, "media_project": func() any { return &MediaProject{} },
	"media_session": func() any { return &MediaSession{} }, "stream_key": func() any { return &StreamKey{} },
	"media_session_billing": func() any { return &MediaSessionBilling{} }, "room_channel_media_settings": func() any { return &RoomChannelMediaSettings{} },
	"live_view":             func() any { return &MediaLiveView{} },
	"member_token_response": func() any { return &MemberTokenResponse{} }, "admin_capacity": func() any { return &AdminCapacity{} },
	"admin_sessions": func() any { return &AdminSessions{} }, "admin_audits": func() any { return &AdminAudits{} },
	"admin_prism": func() any { return &AdminPrism{} }, "topology_update": func() any { return &TopologyUpdate{} },
	"api_error": func() any { return &APIError{} }, "capacity_report_ack": func() any { return &MediaAck{} },
	"usage_report_ack": func() any { return &MediaAck{} }, "session_event_ack": func() any { return &MediaAck{} },
	"cert_request_ack": func() any { return &MediaAck{} }, "member_token_request": func() any { return &MemberTokenRequest{} },
	"playback_token_request": func() any { return &PlaybackTokenRequest{} }, "bucket_access": func() any { return &BucketAccess{} },
	"bucket_sign_request": func() any { return &BucketSignRequest{} }, "bucket_sign_response": func() any { return &BucketSignResponse{} },
	"node_recording": func() any { return &NodeRecording{} }, "recording_file": func() any { return &RecordingFile{} },
	"node_offer_request": func() any { return &MediaNodeOfferRequest{} }, "node_offer_request_ack": func() any { return &MediaAck{} },
	"ladder_request": func() any { return &LadderRequest{} },
	"recording":      func() any { return &Recording{} }, "create_session_request": func() any { return &CreateSessionRequest{} },
	"recording_key_post": func() any { return &RecordingKeyPost{} },
	"media_channel":      func() any { return &MediaChannel{} }, "media_channel_list": func() any { return &MediaChannelList{} },
	"create_channel_request": func() any { return &CreateChannelRequest{} }, "update_channel_request": func() any { return &UpdateChannelRequest{} },
	"receipt_post": func() any { return &ReceiptPost{} }, "hls_receipt_post": func() any { return &HLSReceiptPost{} },
	"usage_row": func() any { return &UsageRow{} }, "detailed_usage_row": func() any { return &DetailedUsageRow{} },
	"usage_answer": func() any { return &UsageAnswer{} }, "detailed_usage_answer": func() any { return &DetailedUsageAnswer{} }, "hls_receipt_answer": func() any { return &HLSReceiptAnswer{} }, "usage_report_v2_message": func() any { return &UsageReportMessage{} },
}

var clientCommandTypes = map[string]func() any{
	"subscribe": func() any { return &SubscribeCommand{} }, "unsubscribe": func() any { return &UnsubscribeCommand{} },
	"mute": func() any { return &MuteCommand{} }, "mute_participant": func() any { return &MuteParticipantCommand{} },
	"kick": func() any { return &KickCommand{} }, "offer": func() any { return &OfferCommand{} },
	"listener_report": func() any { return &ListenerReportCommand{} }, "set_activities": func() any { return &SetActivitiesCommand{} },
	"receipt": func() any { return &ReceiptCommand{} },
}

func wireGoValid(target any) error {
	switch typed := target.(type) {
	case *BucketAccess:
		return ValidateBucketAccess(*typed)
	case *NodeRecording:
		return ValidateNodeRecording(*typed, typed.Generations != nil)
	case *RecordingFile:
		return ValidateRecordingFile(*typed)
	case *BucketSignRequest:

		return ValidateBucketSignRequestShape(*typed)
	case *JoinResponse:
		if err := ValidateJoinReceipts(*typed); err != nil {
			return err
		}
		if err := ValidateJoinRecord(*typed); err != nil {
			return err
		}
		return ValidateJoinManifestKeys(*typed)
	case *Recording:
		return ValidateRecording(*typed)
	case *MediaSession:
		if err := ValidateMediaSession(*typed); err != nil {
			return err
		}
		if typed.Ladder != nil {
			return ValidateLadder(*typed.Ladder)
		}
	case *CreateSessionRequest:
		return ValidateCreateSessionRequest(*typed)
	case *RecordingKeyPost:
		return ValidateRecordingKeyPost(*typed)
	case *BucketSignResponse:
		if !ValidBucketSignResponse(*typed) {
			return ErrBucketAccess
		}
	case *SessionEvent:
		return ValidateSessionEvent(*typed)
	case *TrackStateEvent:
		return typed.Validate()
	case *ParticipantEvent:
		return ValidateParticipant(typed.Participant)
	case *WelcomeEvent:
		return validateParticipants(typed.Participants)
	case *SnapshotEvent:
		return validateParticipants(typed.Participants)
	case *SetActivitiesCommand:
		return typed.Validate()
	case *ReceiptCommand:
		return typed.Validate()
	case *ReceiptPost:
		return validateReceiptText(typed.Receipt)
	case *DetailedUsageRow:
		return ValidateDetailedUsageRow(*typed)
	case *DetailedUsageAnswer:
		return ValidateDetailedUsageAnswer(*typed)
	case *ConnectionClosedEvent:
		if typed.ConnectionID != nil && !UsageConnectionIDPattern.MatchString(*typed.ConnectionID) {
			return ErrStrictJSON
		}
	case *HLSReceiptPost:
		return ValidateHLSReceiptPost(*typed)
	case *HLSReceiptAnswer:
		if !nodeIDPattern.MatchString(typed.NodeID) || !UsageConnectionIDPattern.MatchString(typed.ConnectionID) || typed.Sequence < 0 {
			return ErrStrictJSON
		}
	case *UsageReportMessage:
		return ValidateUsageReportV2Message(*typed)
	case *WebhookEvent:
		return ValidateWebhookData(*typed)
	case *MediaNodeOfferRequest:
		return ValidateMediaNodeOfferRequest(*typed)
	case *APIError:
		return ValidateAPIError(*typed)
	case *LadderRequest:
		return ValidateLadderRequest(*typed)
	case *StreamKey:
		return ValidateStreamKey(*typed)
	case *MediaChannel:
		return ValidateMediaChannel(*typed)
	case *MediaChannelList:
		for _, channel := range typed.Channels {
			if err := ValidateMediaChannel(channel); err != nil {
				return err
			}
		}
	case *CreateChannelRequest:
		return ValidateCreateChannelRequest(*typed)
	case *UpdateChannelRequest:
		return ValidateUpdateChannelRequest(*typed)
	case *RoomChannelMediaSettings:
		if typed.Ladder != nil {
			return ValidateLadder(*typed.Ladder)
		}
	case *MediaAck:
		if err := ValidateMediaAck(*typed); err != nil {
			return err
		}
		if typed.Type == NodeOfferRequestAckType {
			var request MediaNodeOfferRequest
			if len(typed.Offer) != 0 {

				var head struct {
					WorkloadID string `json:"workload_id"`
					UnitID     string `json:"unit_id"`
					Epoch      int64  `json:"epoch"`
					Attempt    int64  `json:"attempt"`
				}
				if err := json.Unmarshal(typed.Offer, &head); err != nil {
					return err
				}
				request = MediaNodeOfferRequest{WorkloadID: head.WorkloadID, UnitID: head.UnitID, Epoch: head.Epoch, Attempt: head.Attempt}
			}
			return ValidateMediaNodeOfferAck(*typed, request)
		}
	}
	return nil
}

func validateParticipants(participants []Participant) error {
	for _, participant := range participants {
		if err := ValidateParticipant(participant); err != nil {
			return err
		}
	}
	return nil
}

var serverEventTypes = map[string]func() any{
	"participant_joined": func() any { return &ParticipantEvent{} }, "participant_updated": func() any { return &ParticipantEvent{} },
	"welcome": func() any { return &WelcomeEvent{} }, "active_speakers": func() any { return &ActiveSpeakersEvent{} },
	"connection_closed": func() any { return &ConnectionClosedEvent{} }, "error": func() any { return &ErrorEvent{} },
	"snapshot": func() any { return &SnapshotEvent{} }, "listener_count": func() any { return &ListenerCountEvent{} },
	"track_published": func() any { return &TrackPublishedEvent{} }, "track_state": func() any { return &TrackStateEvent{} },
}

func checkWire(dir string, report *VectorReport) error {
	var file struct {
		Valid []struct {
			Schema string          `json:"schema"`
			Name   string          `json:"name"`
			Value  json.RawMessage `json:"value"`
		} `json:"valid"`
		Invalid []struct {
			Schema string          `json:"schema"`
			Name   string          `json:"name"`
			Value  json.RawMessage `json:"value"`
		} `json:"invalid"`
		SignChecks []struct {
			Name    string            `json:"name"`
			Grant   BucketAccess      `json:"grant"`
			Request BucketSignRequest `json:"request"`
			Expect  bool              `json:"expect"`
		} `json:"bucket_sign_checks"`
		OpusFmtp []struct {
			Name   string `json:"name"`
			Use    string `json:"use"`
			Source string `json:"source"`
			Fmtp   string `json:"fmtp"`
		} `json:"opus_fmtp"`
		ActivityChecks []struct {
			Name       string   `json:"name"`
			Kind       *string  `json:"kind"`
			Activities []string `json:"activities"`
			Expect     string   `json:"expect"`
		} `json:"set_activities_checks"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "media-wire-v1.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	for _, vector := range file.Valid {
		report.count("wire")
		factory := wireTypes[vector.Schema]
		if vector.Schema == "server_event" {
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(vector.Value, &head)
			factory = serverEventTypes[head.Type]
		}
		if vector.Schema == "client_command" {
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(vector.Value, &head)
			factory = clientCommandTypes[head.Type]
		}
		if factory == nil {
			report.fail("wire %s/%s: no Go type", vector.Schema, vector.Name)
			continue
		}
		target := factory()
		if err := UnmarshalStrict(vector.Value, target); err != nil {
			report.fail("wire %s/%s: %v", vector.Schema, vector.Name, err)
			continue
		}
		if err := wireGoValid(target); err != nil {
			report.fail("wire %s/%s: %v", vector.Schema, vector.Name, err)
		}
		switch typed := target.(type) {
		case *SessionEvent:
			if _, err := DecodeSessionEventBody(typed.Event); err != nil {
				report.fail("wire %s/%s: event body: %v", vector.Schema, vector.Name, err)
			}
		case *WebhookEvent:
			dataFactory := WebhookDataTypes[typed.Type]
			if dataFactory == nil || UnmarshalStrict(typed.Data, dataFactory()) != nil {
				report.fail("wire %s/%s: webhook data does not decode", vector.Schema, vector.Name)
			}
		}
	}
	if len(file.SignChecks) == 0 {
		report.fail("wire bucket_sign_checks: no vectors")
	}
	for _, vector := range file.SignChecks {
		report.count("wire")
		if got := ValidBucketSignRequest(vector.Request, vector.Grant); got != vector.Expect {
			report.fail("wire bucket_sign_checks/%s: got %v, want %v", vector.Name, got, vector.Expect)
		}
	}

	if len(file.OpusFmtp) == 0 {
		report.fail("wire opus_fmtp: no vectors")
	}
	for _, vector := range file.OpusFmtp {
		report.count("wire")
		got := OpusFmtpWHEPSlot
		if vector.Use == "publish" {
			got = OpusFmtpFor(vector.Source)
		} else if vector.Use != "whep_slot" {
			got = "unknown use " + vector.Use
		}
		if got != vector.Fmtp {
			report.fail("wire opus_fmtp/%s: got %s, want %s", vector.Name, got, vector.Fmtp)
		}
	}

	if len(file.ActivityChecks) == 0 {
		report.fail("wire set_activities_checks: no vectors")
	}
	for _, vector := range file.ActivityChecks {
		report.count("wire")
		kind := ""
		if vector.Kind != nil {
			kind = *vector.Kind
		}
		got := SetActivitiesError(kind, vector.Activities)
		if got == "" {
			got = "ok"
		}
		if got != vector.Expect {
			report.fail("wire set_activities_checks/%s: got %s, want %s", vector.Name, got, vector.Expect)
		}
	}

	for _, vector := range file.Invalid {
		switch vector.Schema {
		case "bucket_access", "node_recording", "bucket_sign_request", "bucket_sign_response", "recording_file", "join_response",
			"session_event", "node_offer_request", "node_offer_request_ack", "api_error", "capacity_report_ack", "usage_report_ack",
			"session_event_ack", "cert_request_ack", "ladder_request", "stream_key", "media_channel", "media_channel_list", "create_channel_request", "update_channel_request",
			"webhook_body", "receipt_post", "hls_receipt_post", "hls_receipt_answer", "usage_report_v2_message", "detailed_usage_row", "detailed_usage_answer",
			"recording", "media_session", "create_session_request", "recording_key_post":
		default:
			continue
		}
		report.count("wire")
		target := wireTypes[vector.Schema]()
		if UnmarshalStrict(vector.Value, target) == nil && wireGoValid(target) == nil {
			report.fail("wire invalid %s/%s: accepted by the Go validators", vector.Schema, vector.Name)
		}
	}
	return nil
}

const VectorSumsFile = "SHA256SUMS"

func WriteVectorSums(dir string) error {
	names, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	sort.Strings(names)
	var out strings.Builder
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(data)
		out.WriteString(hex.EncodeToString(digest[:]) + "  " + filepath.Base(name) + "\n")
	}
	return os.WriteFile(filepath.Join(dir, VectorSumsFile), []byte(out.String()), 0o644)
}

func checkVectorSums(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, VectorSumsFile))
	if err != nil {
		return []string{"SHA256SUMS: " + err.Error()}
	}
	failures := []string{}
	listed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		digest, name, ok := strings.Cut(line, "  ")
		if !ok {
			failures = append(failures, "SHA256SUMS: malformed line "+line)
			continue
		}
		listed[name] = true
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			failures = append(failures, "SHA256SUMS: missing "+name)
			continue
		}
		sum := sha256.Sum256(content)
		if hex.EncodeToString(sum[:]) != digest {
			failures = append(failures, "SHA256SUMS: "+name+" does not match its digest")
		}
	}
	names, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, name := range names {
		if !listed[filepath.Base(name)] {
			failures = append(failures, "SHA256SUMS: unlisted "+filepath.Base(name))
		}
	}
	return failures
}

func checkCredentials(dir string, report *VectorReport) error {
	var file struct {
		Secret string `json:"secret"`
		Valid  []struct {
			Name       string             `json:"name"`
			Credential PlaybackCredential `json:"credential"`
			Value      string             `json:"value"`
			SessionID  string             `json:"session_id"`
			NowMS      int64              `json:"now_ms"`
		} `json:"valid"`
		Invalid []struct {
			Name      string `json:"name"`
			Value     string `json:"value"`
			SessionID string `json:"session_id"`
			NowMS     int64  `json:"now_ms"`
			Expect    string `json:"expect"`
		} `json:"invalid"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "media-playback-credential-v1.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	secret := hexBytes(file.Secret)
	codes := map[error]string{ErrCredentialMalformed: "credential_malformed", ErrCredentialInvalid: "credential_invalid",
		ErrCredentialSessionMismatch: "credential_session_mismatch", ErrCredentialExpired: "credential_expired"}
	for _, vector := range file.Valid {
		report.count("credential")
		minted, err := MintPlaybackCredential(secret, vector.Credential)
		if err != nil || minted != vector.Value {
			report.fail("credential valid/%s: minted value differs", vector.Name)
		}
		got, err := VerifyPlaybackCredential(vector.Value, secret, vector.SessionID, vector.NowMS)
		if err != nil || got != vector.Credential {
			report.fail("credential valid/%s: %v", vector.Name, err)
		}
	}
	for _, vector := range file.Invalid {
		report.count("credential")
		_, err := VerifyPlaybackCredential(vector.Value, secret, vector.SessionID, vector.NowMS)
		if got := codes[err]; got != vector.Expect {
			report.fail("credential invalid/%s: got %q (%v), want %s", vector.Name, got, err, vector.Expect)
		}
	}
	return nil
}
