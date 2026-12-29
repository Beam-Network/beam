package roommediatest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const OfferRevision = 7

type Transcode struct {
	Spec domain.Spec

	offer   *mc.Topology
	ingest  *httptest.Server
	pin     string
	marker  string
	pulls   atomic.Int64
	stopped chan struct{}
}

func NewTranscode(t testing.TB) *Transcode {
	t.Helper()
	offer := fixtureTopology(t)
	now := time.Now()
	offer.IssuedAtMS, offer.ExpiresAtMS, offer.Revision = now.UnixMilli(), now.Add(time.Hour).UnixMilli(), OfferRevision

	for index := range offer.Nodes {
		offer.Nodes[index].State, offer.Nodes[index].Endpoints, offer.Nodes[index].TLSCertificateSHA256 = "starting", []mc.TopologyEndpoint{}, nil
	}
	b := &Transcode{offer: offer, stopped: make(chan struct{})}

	dir := t.TempDir()
	b.marker = filepath.Join(dir, "encoder-runs")
	encoder := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho run >> '" + b.marker + "'\nexec cat > /dev/null\n"
	if err := os.WriteFile(encoder, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEAM_MEDIA_TRANSCODE_RUNTIME", "local")
	t.Setenv("BEAM_MEDIA_FFMPEG", encoder)
	t.Setenv("BEAM_MEDIA_TRANSCODE_GPU", "off")

	b.ingest = httptest.NewTLSServer(http.HandlerFunc(b.serveSource))
	t.Cleanup(b.ingest.Close)
	t.Cleanup(func() { close(b.stopped) })
	digest := sha256.Sum256(b.ingest.Certificate().Raw)
	b.pin = hex.EncodeToString(digest[:])

	details := map[string]any{"session_id": offer.SessionID, "profile": mc.ProfileTranscodeV1, "node_id": offer.View.NodeID,
		"role": mc.RoleTranscode, "topology": json.RawMessage(mustWire(t, offer)), "service_token": fixtureServiceToken(t),
		"content_keys": nil, "playback_secret": nil, "recording": nil, "resume_from_sequence": 0, "replay": false,
		"heartbeat_timeout_ms": 30000}
	encodedDetails, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "mwl_transcode-1", Kind: domain.KindRoomMedia,
		RoomID: "mprj_test0000000000000000000000", ChannelID: offer.SessionID, SourceMemberID: "media:mprj_test0000000000000000000000",
		TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 3, UnitID: "mwl_transcode-1:unit", Epoch: 1, Attempt: 1,
		ExpiresAt: now.Add(time.Hour).UTC()}
	payload, err := json.Marshal(contracts.RoomWorkerSpec[json.RawMessage]{Schema: contracts.RoomWorkloadSchema,
		Identity: identity, Details: encodedDetails})
	if err != nil {
		t.Fatal(err)
	}
	b.Spec = domain.Spec{WorkloadID: identity.WorkloadID, AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: payload,
		Identity: domain.Identity{WorkerID: "worker-transcode-1", NodeID: "node"}}
	return b
}

func (b *Transcode) View(t testing.TB, revision int64) *mc.Topology {
	t.Helper()
	var view mc.Topology
	if err := json.Unmarshal(mustWire(t, b.offer), &view); err != nil {
		t.Fatal(err)
	}
	view.Revision = revision
	for index := range view.Nodes {
		node := &view.Nodes[index]
		node.State = "active"
		if node.Role == mc.RoleIngest {
			pin := b.pin
			node.Endpoints = []mc.TopologyEndpoint{{Kind: "pull", URL: b.ingest.URL + "/v1/pull/" + view.SessionID}}
			node.TLSCertificateSHA256 = &pin
		}
	}
	checked, err := mc.ValidateTopologyJSON(mustWire(t, &view))
	if err != nil {
		t.Fatal(err)
	}
	return checked
}

func (b *Transcode) UpdateMessage(t testing.TB, revision int64) json.RawMessage {
	t.Helper()
	var identity contracts.RoomWorkerSpec[json.RawMessage]
	if err := json.Unmarshal(b.Spec.Payload, &identity); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(contracts.MediaTopologyUpdateWire{Type: mc.TopologyUpdateType, SchemaVersion: contracts.RoomWorkloadSchema,
		Kind: domain.KindRoomMedia, WorkloadID: identity.Identity.WorkloadID, UnitID: identity.Identity.UnitID,
		Epoch: identity.Identity.Epoch, Attempt: identity.Identity.Attempt, Topology: mustWire(t, b.View(t, revision)), SentAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func (b *Transcode) Pulls() int64 { return b.pulls.Load() }

func (b *Transcode) Encoders() int {
	data, _ := os.ReadFile(b.marker)
	return strings.Count(string(data), "run\n")
}

func (b *Transcode) serveSource(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet || !strings.HasSuffix(request.URL.Path, "/source") {
		http.NotFound(response, request)
		return
	}
	b.pulls.Add(1)
	response.Header().Set("Content-Type", "video/mp2t")
	track := &mpegts.Track{Codec: &tscodecs.H264{}}
	writer := &mpegts.Writer{W: response, Tracks: []*mpegts.Track{track}}
	if err := writer.Initialize(); err != nil {
		return
	}
	sps := []byte{0x67, 0x42, 0xc0, 0x1e, 0xd9, 0x00, 0xa0, 0x47, 0xfe, 0xc8}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	for frame := int64(0); frame < 30; frame++ {
		au := [][]byte{{0x41, 0x9a, 0x00}}
		if frame == 0 {
			au = [][]byte{sps, pps, {0x65, 0x88, 0x84, 0x00}}
		}
		if err := writer.WriteH264(track, frame*3000, frame*3000, au); err != nil {
			return
		}
	}
	if flusher, ok := response.(http.Flusher); ok {
		flusher.Flush()
	}
	select {
	case <-request.Context().Done():
	case <-b.stopped:
	}
}

func fixtureOffer(t testing.TB) map[string]json.RawMessage {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "..", "contracts", "testdata", "room-media", "valid", "offer-transcode-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Payload struct {
			Details map[string]json.RawMessage `json:"details"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	return vector.Payload.Details
}

func fixtureTopology(t testing.TB) *mc.Topology {
	t.Helper()
	topology, err := mc.ValidateTopologyJSON(fixtureOffer(t)["topology"])
	if err != nil {
		t.Fatal(err)
	}
	return topology
}

func fixtureServiceToken(t testing.TB) string {
	t.Helper()
	var token string
	if err := json.Unmarshal(fixtureOffer(t)["service_token"], &token); err != nil {
		t.Fatal(err)
	}
	return token
}

func mustWire(t testing.TB, topology *mc.Topology) []byte {
	t.Helper()
	encoded, err := mc.MarshalWire(topology)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
