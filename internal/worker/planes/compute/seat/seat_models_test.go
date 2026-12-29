package seat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type boundModelHub struct {
	server   *httptest.Server
	revision string
	files    map[string][]byte
	mu       sync.Mutex
	gets     map[string]int
}

func newBoundModelHub(t *testing.T) *boundModelHub {
	hub := &boundModelHub{revision: strings.Repeat("e", 40), gets: map[string]int{},
		files: map[string][]byte{"config.json": []byte(`{"model_type":"qwen2"}`), "weights/model.safetensors": []byte("weights")}}
	hub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/org/base/resolve/"+hub.revision+"/")
		data, ok := hub.files[path]
		if !ok || path == r.URL.Path {
			http.NotFound(w, r)
			return
		}
		hub.mu.Lock()
		hub.gets[path]++
		hub.mu.Unlock()
		http.ServeContent(w, r, filepath.Base(path), time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(hub.server.Close)
	t.Setenv(modelserve.EnvHFEndpoint, hub.server.URL)
	return hub
}

func (hub *boundModelHub) downloads() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	total := 0
	for _, count := range hub.gets {
		total += count
	}
	return total
}

func (hub *boundModelHub) model(wrong string) runcontrol.BoundModel {
	files := []runcontrol.ServedModelFile{}
	for _, path := range []string{"config.json", "weights/model.safetensors"} {
		sum := sha256.Sum256(hub.files[path])
		digest := hex.EncodeToString(sum[:])
		if path == wrong {
			digest = strings.Repeat("0", 64)
		}
		files = append(files, runcontrol.ServedModelFile{Path: path, SizeBytes: int64(len(hub.files[path])), SHA256: digest})
	}
	return runcontrol.BoundModel{Source: "huggingface", Repo: "org/base", Revision: hub.revision, Format: "transformers", Files: files}
}

func boundModelSeat(scratch, attempt string, runtime string, models map[string]runcontrol.BoundModel) *seatHost {
	seat := runseat.Seat{RunID: "drun_models", SeatID: "seat_" + attempt, AttemptID: attempt, Lifetime: "task",
		Slots: []runseat.SlotAction{{Slot: "train", Package: "@beam/trainer", Version: "1.0.0",
			Sandbox: contracts.ActionSandbox{Runtime: runtime, OCIImage: "registry.example/trainer@sha256:" + strings.Repeat("b", 64)},
			Models:  models}}}
	return &seatHost{actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: scratch}}, seat: seat,
		directory: runseat.SeatDirectory(scratch, attempt),
		spec:      domain.Spec{Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: 1 << 30}}}
}

func TestSeatMountsItsBoundModelsReadOnly(t *testing.T) {
	hub := newBoundModelHub(t)
	scratch := t.TempDir()
	host := boundModelSeat(scratch, "att_models_1", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"baseModel": hub.model("")})
	if failure := host.fetchModels(context.Background()); failure != nil {
		t.Fatalf("fetchModels: %v", failure)
	}
	view := host.models["train"]["baseModel"]
	if view != filepath.Join(host.directory, "models", "train", "baseModel") {
		t.Fatalf("view %q", view)
	}

	var listed []string
	_ = filepath.WalkDir(view, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			relative, _ := filepath.Rel(view, path)
			listed = append(listed, filepath.ToSlash(relative))
		}
		return err
	})
	slices.Sort(listed)
	if !slices.Equal(listed, []string{"config.json", "weights/model.safetensors"}) {
		t.Fatalf("model folder holds %v", listed)
	}
	if data, err := os.ReadFile(filepath.Join(view, "weights", "model.safetensors")); err != nil || string(data) != "weights" {
		t.Fatalf("weights: %q %v", data, err)
	}

	execution := host.sandbox(host.seat.Slots[0], t.TempDir(), time.Minute)
	if len(execution.Models) != 1 || execution.Models["baseModel"] != view {
		t.Fatalf("sandbox models %v, want baseModel at %s", execution.Models, view)
	}
	if hub.downloads() != 2 {
		t.Fatalf("%d downloads, want 2", hub.downloads())
	}

	second := boundModelSeat(scratch, "att_models_2", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"base": hub.model("")})
	if failure := second.fetchModels(context.Background()); failure != nil {
		t.Fatalf("second fetchModels: %v", failure)
	}
	if hub.downloads() != 2 {
		t.Fatalf("the second seat downloaded again: %d downloads", hub.downloads())
	}
	if data, err := os.ReadFile(filepath.Join(second.models["train"]["base"], "config.json")); err != nil || string(data) != `{"model_type":"qwen2"}` {
		t.Fatalf("second seat's config: %q %v", data, err)
	}
}

func TestSeatRefusesABoundModelWhoseDigestDiffers(t *testing.T) {
	hub := newBoundModelHub(t)
	host := boundModelSeat(t.TempDir(), "att_models_bad", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"baseModel": hub.model("weights/model.safetensors")})
	failure := host.fetchModels(context.Background())
	if failure == nil || failure.code != "model_unavailable" {
		t.Fatalf("failure %v, want model_unavailable", failure)
	}
	if !strings.Contains(failure.detail, "model baseModel") || !strings.Contains(failure.detail, "weights/model.safetensors") || strings.Contains(failure.detail, hub.server.URL) {
		t.Fatalf("detail %q names the model slot and the file, never the URL", failure.detail)
	}
}

func TestSeatRefusesBoundModelsItCannotHold(t *testing.T) {
	hub := newBoundModelHub(t)
	for name, test := range map[string]struct {
		host   *seatHost
		detail string
	}{
		"scratch": {boundModelSeat(t.TempDir(), "att_small", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"baseModel": hub.model("")}), "scratch"},
		"wasi":    {boundModelSeat(t.TempDir(), "att_wasi", computehost.SandboxWASI, map[string]runcontrol.BoundModel{"baseModel": hub.model("")}), "OCI slots only"},
		"hub": {boundModelSeat(t.TempDir(), "att_hub", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"baseModel": {Source: "beam-hub", Endpoint: "https://hub.example.com",
			Repo: "org/base", Revision: hub.revision, Format: "transformers", Files: hub.model("").Files}}), "Beam Hub"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "scratch" {
				test.host.spec.Resources.ScratchBytes = 8
			}
			failure := test.host.fetchModels(context.Background())
			if failure == nil || failure.code != "model_unavailable" || failure.retryable || !strings.Contains(failure.detail, test.detail) {
				t.Fatalf("failure %+v, want model_unavailable naming %q", failure, test.detail)
			}
		})
	}
	if hub.downloads() != 0 {
		t.Fatalf("%d downloads for refused models", hub.downloads())
	}
}

func TestSeatHoldsItsBoundModelsAgainstEviction(t *testing.T) {
	hub := newBoundModelHub(t)
	scratch := t.TempDir()
	host := boundModelSeat(scratch, "att_models_evict", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"base": hub.model("")})
	host.actions.Config.ModelCacheBytes = 1
	if failure := host.fetchModels(context.Background()); failure != nil {
		t.Fatalf("fetchModels: %v", failure)
	}
	view := host.models["train"]["base"]
	cache := host.modelCache(scratch)
	if removed := cache.Evict(context.Background()); len(removed) != 0 {
		t.Fatalf("evicted %v while its seat uses it", removed)
	}
	folders := filepath.Join(scratch, "serve-models", "huggingface", "*", "org--base", "*")
	if held, _ := filepath.Glob(folders); len(held) != 1 {
		t.Fatalf("the model a seat uses was evicted: %v", held)
	}
	if info, err := os.Stat(filepath.Join(view, "weights", "model.safetensors")); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("the view's file is not read-only and world-readable: %v", err)
	}
	host.releaseModels(true)
	if _, err := os.Stat(view); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the ended seat's views were kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(host.directory, seatModelsRecord)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the ended seat's record was kept: %v", err)
	}
	waitEvicted(t, cache, folders)
	if usage := cache.Usage(); usage > 1 {
		t.Fatalf("%d bytes used after eviction, over the budget", usage)
	}
}

func waitEvicted(t *testing.T, cache interface {
	Evict(context.Context) []string
}, folders string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {

		cache.Evict(context.Background())
		if held, _ := filepath.Glob(folders); len(held) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the released model was never evicted")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRestoredSeatKeepsItsModel(t *testing.T) {
	hub := newBoundModelHub(t)
	scratch := t.TempDir()
	host := boundModelSeat(scratch, "att_models_restored", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"base": hub.model("")})
	host.actions.Config.ModelCacheBytes = 1
	if failure := host.fetchModels(context.Background()); failure != nil {
		t.Fatalf("fetchModels: %v", failure)
	}

	host.releaseModels(false)
	cache := host.modelCache(scratch)
	folders := filepath.Join(scratch, "serve-models", "huggingface", "*", "org--base", "*")
	for range 3 {
		cache.Evict(context.Background())
	}
	if held, _ := filepath.Glob(folders); len(held) != 1 {
		t.Fatalf("a restored seat's model was evicted: %v", held)
	}
	sweepSeatModels(context.Background(), scratch)
	if _, err := os.Stat(filepath.Join(host.directory, "models")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the sweep kept a stopped seat's views: %v", err)
	}
	waitEvicted(t, cache, folders)

	live := boundModelSeat(scratch, "att_models_live", computehost.SandboxOCI, map[string]runcontrol.BoundModel{"base": hub.model("")})
	if failure := live.fetchModels(context.Background()); failure != nil {
		t.Fatalf("fetchModels: %v", failure)
	}
	defer live.releaseModels(true)
	sweepSeatModels(context.Background(), scratch)
	if _, err := os.Stat(live.models["train"]["base"]); err != nil {
		t.Fatalf("the sweep removed a live seat's views: %v", err)
	}
}

func TestServeSeatPreparesItsModelInTheCache(t *testing.T) {
	hub := newBoundModelHub(t)
	scratch := t.TempDir()
	model := hub.model("")
	served := runcontrol.ServedModel{Source: model.Source, Repo: model.Repo, Revision: model.Revision, Format: model.Format, Files: model.Files}
	prepare := func(attempt string) *seatServe {
		host := boundModelSeat(scratch, attempt, computehost.SandboxOCI, nil)
		serve := &seatServe{host: host}
		cache := host.modelCache(scratch)
		if failure := serve.prepareModels(context.Background(), cache, modelserve.NewHuggingFace(cache.Root()), servedModelSource(served)); failure != nil {
			t.Fatalf("prepareModels: %v", failure)
		}
		return serve
	}
	first := prepare("att_serve_1")
	defer first.host.releaseModels(true)
	if len(first.host.modelFolders) != 1 || hub.downloads() != 2 {
		t.Fatalf("folders %v, %d downloads", first.host.modelFolders, hub.downloads())
	}
	if references := seatModelReferences(scratch); len(references) != 1 || references[0] != first.host.modelFolders[0] {
		t.Fatalf("references %v", references)
	}
	info, err := os.Stat(filepath.Join(first.host.modelFolders[0], "config.json"))
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("a served model's file: %v", err)
	}
	second := prepare("att_serve_2")
	defer second.host.releaseModels(true)
	if hub.downloads() != 2 || second.host.modelFolders[0] != first.host.modelFolders[0] {
		t.Fatalf("the second serve seat downloaded again: %d downloads", hub.downloads())
	}
}
