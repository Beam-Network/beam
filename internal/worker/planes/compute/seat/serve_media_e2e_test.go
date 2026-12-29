package seat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestServeMediaE2E(t *testing.T) {
	if os.Getenv("BEAM_SERVE_MEDIA_E2E") != "1" {
		t.Skip("BEAM_SERVE_MEDIA_E2E=1 runs a real program in a container on live media")
	}
	env := func(name, fallback string) string {
		if value := strings.TrimSpace(os.Getenv("BEAM_SERVE_MEDIA_E2E_" + name)); value != "" {
			return value
		}
		return fallback
	}
	programDir, modelDir, video := env("PROGRAM", ""), env("MODEL", ""), env("VIDEO", "")
	if programDir == "" || modelDir == "" || video == "" {
		t.Fatal("BEAM_SERVE_MEDIA_E2E_PROGRAM, _MODEL and _VIDEO are required")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("needs ffmpeg")
	}
	operation := env("OPERATION", "detect-live")
	seconds, _ := strconv.Atoi(env("SECONDS", "20"))
	outDir := env("OUT", "")
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()

	var action struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Catalog struct {
			Predict json.RawMessage `json:"predict"`
		} `json:"catalog"`
	}
	raw, err := os.ReadFile(filepath.Join(programDir, "beam-action.json"))
	if err != nil || json.Unmarshal(raw, &action) != nil || len(action.Catalog.Predict) == 0 {
		t.Fatalf("%s has no beam-action.json catalog.predict", programDir)
	}
	manifest := action.Catalog.Predict
	if _, err := modelserve.ParseManifest(manifest); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	archive := packServeProgram(t, programDir, raw)
	archiveDigest := sha256.Sum256(archive)
	digest := hex.EncodeToString(archiveDigest[:])
	scratch := computetest.ShortScratch(t)
	cacheRoot := filepath.Join(scratch, "cache")
	if err := os.MkdirAll(filepath.Join(cacheRoot, "sha256", digest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheRoot, "sha256", digest, "artifact"), archive, 0o600); err != nil {
		t.Fatal(err)
	}

	repo := env("REPO", "onnx-community/rtdetr_r18vd")
	revision := filepath.Base(modelDir)
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(revision) {
		revision = strings.Repeat("b", 40)
	}
	modelFiles := map[string][]byte{}
	_ = filepath.WalkDir(modelDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.HasSuffix(path, ".sha256") {
			return err
		}
		relative, _ := filepath.Rel(modelDir, path)
		data, readErr := os.ReadFile(path)
		if readErr == nil {
			modelFiles[filepath.ToSlash(relative)] = data
		}
		return readErr
	})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, found := strings.CutPrefix(r.URL.Path, "/"+repo+"/resolve/"+revision+"/")
		if content, ok := modelFiles[name]; found && ok {
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(content))
			return
		}
		http.NotFound(w, r)
	}))
	defer hub.Close()
	t.Setenv(modelserve.EnvHFEndpoint, hub.URL)
	names := make([]string, 0, len(modelFiles))
	for name := range modelFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	files := make([]runcontrol.ServedModelFile, 0, len(names))
	for _, name := range names {
		sum := sha256.Sum256(modelFiles[name])
		files = append(files, runcontrol.ServedModelFile{Path: name, SizeBytes: int64(len(modelFiles[name])), SHA256: hex.EncodeToString(sum[:])})
	}
	entry := env("ENTRY", "onnx/model.onnx")

	canonical, err := runcontrol.JCS(manifest)
	if err != nil {
		t.Fatal(err)
	}
	predictSum := sha256.Sum256(canonical)
	ticket := "ticket-serve-media-e2e"
	ticketSum := sha256.Sum256([]byte(ticket))
	serveSpec := runseat.Serve{Slot: "serve", PredictSHA256: hex.EncodeToString(predictSum[:]),
		Model: runcontrol.ServedModel{Source: "huggingface", Repo: repo, Revision: revision, Format: env("FORMAT", "onnx"), Entry: &entry, Files: files},
		Ticket: runcontrol.ServeTicket{TicketID: "stk_e2e", SHA256: hex.EncodeToString(ticketSum[:]),
			ExpiresAt: time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)},
		ImagePullRegistries: strings.Split(env("REGISTRIES", "ghcr.io"), ",")}
	seat := runseat.Seat{SeatID: "seat_media_e2e", AttemptID: "attempt_media_e2e", MemoryBytes: 3 << 30, Serve: &serveSpec,
		Slots: []runseat.SlotAction{{Slot: "serve", Package: action.Name, Version: action.Version, ArtifactSHA256: "sha256:" + digest,
			RegistryArtifact: contracts.ActionRegistryArtifact{URL: "https://registry.invalid/" + action.Name}}}}
	host := &seatHost{actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: scratch, CacheRoot: cacheRoot}}, seat: seat,
		spec:      domain.Spec{Resources: domain.Resources{CPUMillis: 4000, MemoryBytes: 3 << 30}},
		directory: filepath.Join(scratch, "seat"), done: make(chan struct{})}
	if err := os.MkdirAll(host.directory, 0o700); err != nil {
		t.Fatal(err)
	}
	mounts, err := serve.NewServeMounts(scratch, computetest.NewDirectServer(t))
	if err != nil {
		t.Fatal(err)
	}
	s := &seatServe{host: host, serve: serveSpec, mounter: mounts}
	started := time.Now()
	if failure := s.start(ctx); failure != nil {
		t.Fatalf("seat start: %+v", failure)
	}
	defer s.close()
	var runtime *runcontrol.SeatEndpoint
	host.mu.Lock()
	for _, event := range host.state.Events {
		if event.Runtime != nil {
			runtime = event.Runtime
		}
	}
	host.mu.Unlock()
	if runtime == nil {
		t.Fatal("the seat reported no serve runtime")
	}
	client := computetest.ServeMediaClient{BaseURL: runtime.BaseURL, Fingerprint: runtime.TLSCertificateSHA256, SeatID: seat.SeatID, Ticket: ticket}
	t.Logf("seat ready in %s at %s", time.Since(started).Round(time.Second), runtime.BaseURL)

	serviceID := "msvc_mediae2e01"
	startService := func() {
		begun := time.Now()
		answer := client.Op(t, modelserve.OperationStart, map[string]any{"serviceId": serviceID, "predict": json.RawMessage(manifest)})
		if last := answer.Wait(t, 25*time.Minute); last["type"] != "result" {
			t.Fatalf("serve.start: %v", last)
		}
		t.Logf("serve.start ready in %s", time.Since(begun).Round(time.Second))
	}
	startService()

	sources := map[string]string{}
	for _, codec := range []string{"vp8", "h264"} {
		file := filepath.Join(scratch, "source."+codec)
		args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", video, "-an", "-t", "20", "-vf", "scale=640:-2,fps=25"}
		if codec == "vp8" {
			file += ".webm"
			args = append(args, "-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "1500k", "-auto-alt-ref", "0",
				"-lag-in-frames", "0", "-g", "25", file)
		} else {

			file += ".mkv"
			args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-profile:v", "baseline", "-bf", "0",
				"-g", "25", "-b:v", "1500k", "-x264-params", "repeat-headers=1", file)
		}
		if output, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("encode the %s source: %v: %s", codec, err, output)
		}
		sources[codec] = file
	}

	attachmentSeq := 0

	live := func(t *testing.T, codec string) (*e2eRelay, *computetest.OpLines, string) {
		t.Helper()
		attachmentSeq++
		id := fmt.Sprintf("mmed_e2e%s%02d", codec, attachmentSeq)
		relay := newE2ERelay(t, client, id, codec, sources[codec], outDir)
		attach := client.Op(t, modelserve.OperationMediaAttach, map[string]any{"serviceId": serviceID, "attachmentId": id, "operation": operation,
			"source": map[string]any{"roomId": "btr_room_e2e", "channelId": "camera", "streamId": "flow-1"},
			"result": map[string]any{"channelId": "camera-" + operation}})
		if attach.Status != http.StatusOK {
			t.Fatalf("attach answered %d: %v", attach.Status, attach.Wait(t, 5*time.Second))
		}
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			select {
			case <-attach.Done:
				t.Fatalf("the attach ended early: %v", attach.Last())
			default:
			}
			if lastLive(attach) != nil && relay.frames() >= 10 {
				return relay, attach, id
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("no live result after 3 minutes: %d result frames, %v", relay.frames(), attach.All())
		return nil, nil, ""
	}

	for _, codec := range strings.Split(env("CODECS", "vp8,h264"), ",") {
		codec = strings.TrimSpace(codec)
		t.Run("detach-"+codec, func(t *testing.T) {
			begun := time.Now()
			relay, attach, id := live(t, codec)
			t.Logf("%s: first result frames after %s", codec, time.Since(begun).Round(100*time.Millisecond))
			time.Sleep(time.Duration(seconds) * time.Second)
			progress := lastLive(attach)
			detached := client.Op(t, modelserve.OperationMediaDetach, map[string]any{"serviceId": serviceID, "attachmentId": id})
			if last := detached.Wait(t, 30*time.Second); last["type"] != "result" {
				t.Fatalf("serve.media.detach: %v", last)
			}
			last := attach.Wait(t, 30*time.Second)
			result, _ := last["result"].(map[string]any)
			if last["type"] != "result" || result["reason"] != modelserve.MediaCloseDetached {
				t.Fatalf("attach ended %v", last)
			}
			if reason := awaitPeerEnd(t, relay.link, 10*time.Second); reason != modelserve.MediaLinkDetached {
				t.Fatalf("stream end %q", reason)
			}
			stats := relay.close()
			t.Logf("%s: live progress %v; result %v; relay %s", codec, progress, result, stats)
			if relay.resultCodec() == "" || relay.frames() == 0 {
				t.Fatalf("the relay got no result track: %s", stats)
			}
			if media, _ := client.Status(t)["media"].(map[string]any); media["attachmentId"] != nil {
				t.Fatalf("the seat kept the live view: %v", media)
			}
		})
	}

	t.Run("relay-lost", func(t *testing.T) {
		relay, attach, _ := live(t, "vp8")
		relay.link.Close()
		relay.close()
		last := attach.Wait(t, 30*time.Second)
		result, _ := last["result"].(map[string]any)
		if last["type"] != "result" || result["reason"] != modelserve.MediaEndRelayLost {
			t.Fatalf("attach ended %v", last)
		}
		t.Logf("relay lost: %v", result)
	})

	t.Run("program-crash", func(t *testing.T) {
		relay, attach, _ := live(t, "vp8")
		defer relay.close()
		engine, _ := ociEngineBinary("")
		ids, err := exec.Command(engine, "ps", "-q", "--filter", "label=beam.serve.agent="+computehost.LabelSafe(seat.AttemptID)).Output()
		if err != nil || len(bytes.TrimSpace(ids)) == 0 {
			t.Fatalf("no serving container: %v %s", err, ids)
		}
		if output, err := exec.Command(engine, append([]string{"kill"}, strings.Fields(string(ids))...)...).CombinedOutput(); err != nil {
			t.Fatalf("kill the container: %v %s", err, output)
		}
		last := attach.Wait(t, time.Minute)
		if last["type"] != "error" {
			t.Fatalf("attach ended %v", last)
		}
		if reason := awaitPeerEnd(t, relay.link, 10*time.Second); reason != modelserve.MediaLinkError {
			t.Fatalf("stream end %q", reason)
		}
		t.Logf("program crash: %v", last["error"])
	})

	t.Run("seat-stop", func(t *testing.T) {
		startService()
		relay, _, _ := live(t, "vp8")
		defer relay.close()
		s.close()
		if reason := awaitPeerEnd(t, relay.link, 30*time.Second); reason != modelserve.MediaLinkSessionStopped {
			t.Fatalf("stream end %q", reason)
		}
	})
}

func lastLive(attach *computetest.OpLines) map[string]any {
	lines := attach.All()
	for index := len(lines) - 1; index >= 0; index-- {
		if progress, _ := lines[index]["progress"].(map[string]any); progress != nil && progress["state"] == modelserve.MediaStateLive && progress["fps"] != nil {
			return progress
		}
	}
	return nil
}

type e2eRelay struct {
	t      *testing.T
	link   *modelserve.MediaLink
	source *exec.Cmd
	in     *net.UDPConn
	outDir string
	name   string

	mu                     sync.Mutex
	codec                  string
	packets, marked, asked int
	decoder                *exec.Cmd
	decoderConn            *net.UDPConn
}

func newE2ERelay(t *testing.T, client computetest.ServeMediaClient, id, codec, file, outDir string) *e2eRelay {
	t.Helper()
	relay := &e2eRelay{t: t, outDir: outDir, name: id}
	response, conn := client.OpenStream(t, id, client.Ticket, true)
	if conn == nil {
		t.Fatalf("the stream answered %d", response.StatusCode)
	}
	relay.link = modelserve.NewMediaLink(conn, modelserve.MediaLinkOptions{Side: modelserve.MediaLinkRelay, Handle: relay.handle})
	source := modelserve.MediaLinkRecord{Type: modelserve.MediaRecordCodec, MimeType: modelserve.CodecVP8}
	input := []string{"-re", "-stream_loop", "-1", "-i", file}
	if codec == "h264" {
		source = modelserve.MediaLinkRecord{Type: modelserve.MediaRecordCodec, MimeType: modelserve.CodecH264,
			Fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}
	}
	if err := relay.link.Send(source); err != nil {
		t.Fatal(err)
	}
	in, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	_ = in.SetReadBuffer(4 << 20)
	relay.in = in
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, err := in.Read(buffer)
			if err != nil {
				return
			}
			relay.link.SendRTP(append([]byte(nil), buffer[:n]...))
		}
	}()
	args := append([]string{"-hide_banner", "-loglevel", "error"}, input...)
	args = append(args, "-an", "-c:v", "copy", "-f", "rtp", "-payload_type", "96",
		fmt.Sprintf("rtp://127.0.0.1:%d?pkt_size=1200", in.LocalAddr().(*net.UDPAddr).Port))
	relay.source = exec.Command("ffmpeg", args...)
	relay.source.Stderr = os.Stderr
	if err := relay.source.Start(); err != nil {
		t.Fatal(err)
	}
	return relay
}

func (relay *e2eRelay) handle(record modelserve.MediaLinkRecord) {
	switch record.Type {
	case modelserve.MediaRecordCodec:
		relay.mu.Lock()
		relay.codec = record.MimeType
		relay.mu.Unlock()
		if relay.outDir != "" {
			go relay.startDecoder(record.MimeType)
		}
	case modelserve.MediaRecordKeyframeSource:
		relay.mu.Lock()
		relay.asked++
		relay.mu.Unlock()
	case modelserve.MediaRecordRTP:
		packet := &rtp.Packet{}
		if packet.Unmarshal(record.RTP) != nil {
			return
		}
		relay.mu.Lock()
		relay.packets++
		if packet.Marker {
			relay.marked++
		}
		decoder := relay.decoderConn
		relay.mu.Unlock()
		if decoder != nil {
			_, _ = decoder.Write(record.RTP)
		}
	}
}

func (relay *e2eRelay) startDecoder(codec string) {
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()
	rtpmap, fmtp := "VP8/90000", ""
	if codec == modelserve.CodecH264 {
		rtpmap, fmtp = "H264/90000", "a=fmtp:96 packetization-mode=1\r\n"
	}
	sdp := filepath.Join(relay.outDir, relay.name+".sdp")
	_ = os.WriteFile(sdp, []byte(fmt.Sprintf("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=result\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=video %d RTP/AVP 96\r\na=rtpmap:96 %s\r\n%s", port, rtpmap, fmtp)), 0o600)
	decoder := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-protocol_whitelist", "file,udp,rtp", "-i", sdp,
		"-vf", "fps=1", "-frames:v", "6", filepath.Join(relay.outDir, relay.name+"-%02d.png"))
	decoder.Stderr = os.Stderr
	if decoder.Start() != nil {
		return
	}
	time.Sleep(time.Second)
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		return
	}
	relay.mu.Lock()
	relay.decoder, relay.decoderConn = decoder, conn
	relay.mu.Unlock()
	_ = relay.link.Send(modelserve.MediaLinkRecord{Type: modelserve.MediaRecordKeyframeResult})
}

func (relay *e2eRelay) frames() int {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	return relay.marked
}

func (relay *e2eRelay) resultCodec() string {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	return relay.codec
}

func (relay *e2eRelay) close() string {
	if relay.source != nil && relay.source.Process != nil {
		_ = relay.source.Process.Kill()
		_ = relay.source.Wait()
		relay.source = nil
	}
	_ = relay.in.Close()
	relay.mu.Lock()
	decoder := relay.decoder
	relay.decoder = nil
	stats := fmt.Sprintf("result %s: %d packets, %d frames; %d keyframe-source asks; link dropped %d",
		relay.codec, relay.packets, relay.marked, relay.asked, relay.link.Dropped())
	relay.mu.Unlock()
	if decoder != nil {
		done := make(chan struct{})
		go func() { _ = decoder.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = decoder.Process.Kill()
			<-done
		}
	}
	return stats
}

func packServeProgram(t *testing.T, dir string, action []byte) []byte {
	t.Helper()
	files := map[string][]byte{"beam-action.json": action}
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(dir, path)
		if entry.IsDir() && (relative == "examples" || relative == "image" || entry.Name() == "__pycache__" || entry.Name() == "node_modules" || entry.Name() == ".venv") {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() || relative == "beam-action.json" {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil {
			files[filepath.ToSlash(relative)] = data
		}
		return readErr
	})
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var raw bytes.Buffer
	writer := tar.NewWriter(&raw)
	for _, name := range names {
		if err := writer.WriteHeader(&tar.Header{Name: "package/" + name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = writer.Write(files[name])
	}
	_ = writer.Close()
	var compressed bytes.Buffer
	zipped := gzip.NewWriter(&compressed)
	_, _ = zipped.Write(raw.Bytes())
	_ = zipped.Close()
	return compressed.Bytes()
}
