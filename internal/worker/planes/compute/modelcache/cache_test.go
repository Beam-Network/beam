package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Beam-Network/beam/internal/modelserve"
)

const (
	revisionA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	revisionB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeHub struct {
	mu sync.Mutex

	files map[string][]byte

	keys map[string][]string

	corrupt  map[string]bool
	denied   map[string]bool
	listings map[string]string

	downloads atomic.Int64
	probes    atomic.Int64
}

func newFakeHub() *fakeHub {
	return &fakeHub{files: map[string][]byte{}, keys: map[string][]string{}, corrupt: map[string]bool{}, denied: map[string]bool{}, listings: map[string]string{}}
}

func (hub *fakeHub) add(repo, revision, path string, content []byte) modelserve.ModelFile {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.files[repo+"/"+revision+"/"+path] = content
	return modelserve.ModelFile{Path: path, Size: int64(len(content)), SHA256: digestOf(content)}
}

func (hub *fakeHub) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if rest, ok := strings.CutPrefix(request.URL.Path, "/api/models/"); ok {
		repo, revision, _ := strings.Cut(rest, "/revision/")
		listing, found := hub.listings[repo+"@"+revision]
		if !found {
			http.NotFound(response, request)
			return
		}
		_, _ = response.Write([]byte(listing))
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(request.URL.Path, "/"), "/", 5)
	if len(parts) != 5 || parts[2] != "resolve" {
		http.NotFound(response, request)
		return
	}
	repo, revision, path := parts[0]+"/"+parts[1], parts[3], parts[4]
	if hub.denied[path] {
		http.Error(response, "forbidden", http.StatusForbidden)
		return
	}
	if keys, private := hub.keys[repo]; private {
		allowed := false
		for _, key := range keys {
			allowed = allowed || request.Header.Get("Authorization") == "Bearer "+key
		}
		if !allowed {
			http.Error(response, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	content, found := hub.files[repo+"/"+revision+"/"+path]
	if !found {
		http.NotFound(response, request)
		return
	}
	if request.Header.Get("Range") == "bytes=0-0" {
		hub.probes.Add(1)
		response.WriteHeader(http.StatusPartialContent)
		_, _ = response.Write(content[:1])
		return
	}
	hub.downloads.Add(1)
	if hub.corrupt[path] {
		content = append([]byte("x"), content[1:]...)
	}
	_, _ = response.Write(content)
}

func digestOf(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func huggingFace(cache *Cache, server *httptest.Server) *modelserve.HuggingFace {
	hf := modelserve.NewHuggingFace(cache.Root())
	hf.Endpoint = server.URL
	hf.Client = server.Client()
	return hf
}

func publicModel(repo, revision string, files ...modelserve.ModelFile) modelserve.ModelSource {
	return modelserve.ModelSource{Source: "huggingface", Repo: repo, Revision: revision, Format: "safetensors", Files: files}
}

func mustPrepare(t *testing.T, cache *Cache, hf *modelserve.HuggingFace, source modelserve.ModelSource, access Access) Prepared {
	t.Helper()
	prepared, err := cache.Prepare(context.Background(), hf, source, access, nil)
	if err != nil {
		t.Fatalf("prepare %s@%s: %v", source.Repo, source.Revision, err)
	}
	return prepared
}

func TestPrepareHitAndMiss(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := New(t.TempDir(), 0, t.Logf)
	hf := huggingFace(cache, server)
	weights := []byte(strings.Repeat("weights", 1000))
	config := []byte(`{"layers": 2}`)
	source := publicModel("org/model", revisionA, hub.add("org/model", revisionA, "model.safetensors", weights),
		hub.add("org/model", revisionA, "config.json", config))

	first := mustPrepare(t, cache, hf, source, Access{})
	defer first.Release()
	if got := hub.downloads.Load(); got != 2 || first.Downloaded != int64(len(weights)+len(config)) {
		t.Fatalf("miss: %d downloads, %d bytes", got, first.Downloaded)
	}
	file := filepath.Join(first.Directory, "model.safetensors")
	blob := cache.blobPath(publicScope, digestOf(weights))
	fileInfo, _ := os.Stat(file)
	blobInfo, err := os.Stat(blob)
	if err != nil || !os.SameFile(fileInfo, blobInfo) {
		t.Fatalf("the revision file is not a link to its blob: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o444 {
		t.Fatalf("a blob is not read-only and world-readable: %v", fileInfo.Mode())
	}

	second := mustPrepare(t, cache, hf, source, Access{})
	defer second.Release()
	if got := hub.downloads.Load(); got != 2 || second.Downloaded != 0 || second.Directory != first.Directory {
		t.Fatalf("hit: %d downloads, %d bytes", got, second.Downloaded)
	}

	other := publicModel("org/model", revisionB, hub.add("org/model", revisionB, "model.safetensors", weights),
		hub.add("org/model", revisionB, "config.json", []byte(`{"layers": 3}`)))
	third := mustPrepare(t, cache, hf, other, Access{})
	defer third.Release()
	if got := hub.downloads.Load(); got != 3 || third.Linked != 1 {
		t.Fatalf("blob hit: %d downloads, %d linked", got, third.Linked)
	}
	if !cache.Holds(other.Files) {
		t.Fatal("the cache does not report the revision's files")
	}
	summary := cache.Summarize()
	if len(summary.Digests) != 3 || summary.Bytes != cache.Usage() {
		t.Fatalf("summary %+v", summary)
	}
}

func TestPrivateModelAuthorization(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewTLSServer(hub)
	defer server.Close()
	cache := New(t.TempDir(), 0, t.Logf)
	hf := huggingFace(cache, server)
	hf.HubOrigins = []string{server.URL}
	secret := []byte(strings.Repeat("private weights", 500))
	config := hub.add("org/secret", revisionA, "config.json", []byte(`{"private": true}`))
	file := hub.add("org/secret", revisionA, "model.safetensors", secret)
	hub.keys["org/secret"] = []string{"key-a", "key-c"}
	source := modelserve.ModelSource{Source: "beam-hub", Endpoint: server.URL, Repo: "org/secret", Revision: revisionA,
		Format: "safetensors", Files: []modelserve.ModelFile{config, file}}

	first := mustPrepare(t, cache, hf, source, Access{HubKey: "key-a"})
	first.Release()
	if hub.downloads.Load() != 2 || !strings.Contains(filepath.ToSlash(first.Directory), "/private/") {
		t.Fatalf("private download: %d downloads into %s", hub.downloads.Load(), first.Directory)
	}

	if _, err := cache.Prepare(context.Background(), hf, source, Access{HubKey: "key-b"}, nil); !gated(err) {
		t.Fatalf("an unauthorized key read a cached private model: %v", err)
	}

	if _, err := cache.Prepare(context.Background(), hf, source, Access{}, nil); err == nil {
		t.Fatal("a keyless seat read a private model")
	}

	public := modelserve.ModelSource{Source: "beam-hub", Endpoint: server.URL, Repo: "org/copycat", Revision: revisionA,
		Format: "safetensors", Files: []modelserve.ModelFile{file}}
	copycat := cache.folder(hf, public, Access{})
	if _, err := cache.Prepare(context.Background(), hf, public, Access{}, nil); err == nil {
		t.Fatal("a digest alone read a private file")
	}
	if _, err := os.Stat(filepath.Join(copycat, "model.safetensors")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the private file was laid out for a public request: %v", err)
	}
	if cache.Holds(public.Files) || len(cache.Summarize().Digests) != 0 {
		t.Fatal("a private digest is listed as held")
	}

	probes := hub.probes.Load()
	second := mustPrepare(t, cache, hf, source, Access{HubKey: "key-c"})
	second.Release()
	if hub.downloads.Load() != 2 || second.Downloaded != 0 || hub.probes.Load() != probes+2 {
		t.Fatalf("authorized hit: %d downloads, %d probes", hub.downloads.Load(), hub.probes.Load()-probes)
	}

	hub.mu.Lock()
	hub.denied["model.safetensors"] = true
	hub.mu.Unlock()
	if _, err := cache.Prepare(context.Background(), hf, source, Access{HubKey: "key-c"}, nil); !gated(err) {
		t.Fatalf("a key refused for a file read it from the cache: %v", err)
	}
	hub.mu.Lock()
	hub.denied["model.safetensors"] = false
	hub.mu.Unlock()

	hub.mu.Lock()
	hub.keys["org/secret"] = []string{"key-c"}
	hub.mu.Unlock()
	if _, err := cache.Prepare(context.Background(), hf, source, Access{HubKey: "key-a"}, nil); !gated(err) {
		t.Fatalf("a revoked key read a cached private model: %v", err)
	}

	hf.HubOrigins = nil
	if _, err := cache.Prepare(context.Background(), hf, source, Access{HubKey: "key-c"}, nil); err == nil {
		t.Fatal("a private model came from a Hub the seat may not use")
	}
}

func gated(err error) bool {
	var coded *modelserve.Error
	return errors.As(err, &coded) && coded.Code == modelserve.CodeHFGated
}

func (c *Cache) folder(hf *modelserve.HuggingFace, source modelserve.ModelSource, access Access) string {
	directory, _, _ := c.revision(hf, source, access)
	return directory
}

func TestEvictionRespectsFilesInUse(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	root := t.TempDir()
	cache := New(root, 1<<30, t.Logf)
	hf := huggingFace(cache, server)
	model := func(name string) modelserve.ModelSource {
		content := []byte(name + strings.Repeat("x", 40_000-len(name)))
		return publicModel("org/"+name, revisionA, hub.add("org/"+name, revisionA, "model.bin", content))
	}
	held, old, recent := model("held"), model("oldie"), model("recent")
	inUse := mustPrepare(t, cache, hf, held, Access{})
	mustPrepare(t, cache, hf, old, Access{}).Release()
	mustPrepare(t, cache, hf, recent, Access{}).Release()

	setLastUsed(t, cache, hf, held, "2026-01-01T00:00:00Z")
	setLastUsed(t, cache, hf, old, "2026-01-02T00:00:00Z")
	setLastUsed(t, cache, hf, recent, "2026-01-03T00:00:00Z")

	cache.budget = cache.Usage() - 20_000
	removed := cache.Evict(context.Background())
	if len(removed) != 1 || !strings.Contains(removed[0], "org--oldie") {
		t.Fatalf("evicted %v", removed)
	}
	if _, err := os.Stat(inUse.Directory); err != nil {
		t.Fatalf("a folder in use was evicted: %v", err)
	}
	if cache.Holds(old.Files) || !cache.Holds(held.Files) || !cache.Holds(recent.Files) {
		t.Fatal("the evicted model's blob was kept, or another one dropped")
	}

	cache.budget = cache.Usage() - 20_000
	if removed := cache.Evict(context.Background()); len(removed) != 1 || !strings.Contains(removed[0], "org--recent") {
		t.Fatalf("evicted %v while held is in use", removed)
	}
	cache.budget = cache.Usage() - 20_000
	if removed := cache.Evict(context.Background()); len(removed) != 0 {
		t.Fatalf("evicted %v, a folder in use", removed)
	}
	inUse.Release()
	if removed := cache.Evict(context.Background()); len(removed) != 1 || !strings.Contains(removed[0], "org--held") {
		t.Fatalf("evicted %v after the release", removed)
	}
	if usage := cache.Usage(); usage > cache.budget {
		t.Fatalf("%d bytes used, over %d", usage, cache.budget)
	}

	again := mustPrepare(t, cache, hf, old, Access{})
	again.Release()
	cache.Referenced = func() []string { return []string{again.Directory} }
	cache.budget = 1
	if removed := cache.Evict(context.Background()); len(removed) != 0 {
		t.Fatalf("evicted %v, referenced by a seat", removed)
	}

	stray := filepath.Join(t.TempDir(), "view")
	if err := os.Link(cache.blobPath(publicScope, old.Files[0].SHA256), stray); err != nil {
		t.Fatal(err)
	}
	cache.Referenced = nil
	if removed := cache.Evict(context.Background()); len(removed) != 1 || cache.Usage() > cache.budget {
		t.Fatalf("evicted %v, %d bytes used over %d", removed, cache.Usage(), cache.budget)
	}
	cache.budget = 40_000

	legacy := filepath.Join(root, "huggingface", "huggingface.co", "org--legacy", revisionB)
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "model.bin"), make([]byte, 1<<16), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed := cache.Evict(context.Background()); len(removed) != 1 || !strings.Contains(removed[0], "org--legacy") {
		t.Fatalf("evicted %v", removed)
	}
}

func setLastUsed(t *testing.T, cache *Cache, hf *modelserve.HuggingFace, source modelserve.ModelSource, when string) {
	t.Helper()
	relative, _ := filepath.Rel(cache.root, cache.folder(hf, source, Access{}))
	name := filepath.Join(cache.root, indexFolder, indexKey(filepath.ToSlash(relative))+".json")
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	_ = json.Unmarshal(data, &record)
	record["last_used"] = when
	data, _ = json.Marshal(record)
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRefusesPathsOutsideTheCache(t *testing.T) {
	cache := New(t.TempDir(), 0, nil)
	hf := modelserve.NewHuggingFace(cache.Root())
	for _, source := range []modelserve.ModelSource{
		publicModel("../escape", revisionA, modelserve.ModelFile{Path: "a", Size: 1}),
		publicModel("org/model", "../../x", modelserve.ModelFile{Path: "a", Size: 1}),
		publicModel("org/model", revisionA, modelserve.ModelFile{Path: "../../../a", Size: 1}),
		publicModel("org/model", revisionA, modelserve.ModelFile{Path: "/etc/passwd", Size: 1}),
		{Source: "huggingface", Repo: "org/model", Revision: revisionA, Files: []modelserve.ModelFile{{Path: "a", Size: 1}}},
	} {
		access := Access{}
		if source.Source == "huggingface" && source.Format == "" {
			access.HubKey = "a Hugging Face model is never private here"
		}
		if _, err := cache.Prepare(context.Background(), hf, source, access, nil); err == nil {
			t.Fatalf("prepared %+v", source)
		}
	}
	if entries, _ := os.ReadDir(cache.Root()); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

func TestDefaultBudget(t *testing.T) {
	const gib = int64(1) << 30
	for _, tc := range []struct {
		name                        string
		size, free, cached, scratch int64
		want                        int64
	}{
		{"beyond the declared scratch", 100 * gib, 60 * gib, 10 * gib, 40 * gib, 25 * gib},
		{"at least 1 GiB", 100 * gib, 45 * gib, 0, 40 * gib, gib},
		{"all of a smaller space", 100 * gib, 5*gib + gib/2, 0, gib / 4, gib / 2},
		{"no space", 100 * gib, gib, 0, 0, 0},
	} {
		if got := DefaultBudget(tc.size, tc.free, tc.cached, tc.scratch); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}
