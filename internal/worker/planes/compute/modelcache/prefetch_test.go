package modelcache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
)

func TestParseHints(t *testing.T) {
	hints, err := ParseHints(" org/model@main:*.safetensors|config/*.json , org/other@" + revisionA + ",")
	if err != nil {
		t.Fatal(err)
	}
	if len(hints) != 2 || hints[0].Repo != "org/model" || hints[0].Revision != "main" || len(hints[0].Globs) != 2 ||
		hints[1].Revision != revisionA || len(hints[1].Globs) != 0 {
		t.Fatalf("hints %+v", hints)
	}
	for _, bad := range []string{"org/model", "model@main", "org/model@", "org/model@../x", "org/model@main:[", "https://hub/org/model@main"} {
		if _, err := ParseHints(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) wait(t *testing.T, part string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		for _, line := range l.lines {
			if strings.Contains(line, part) {
				l.mu.Unlock()
				return
			}
		}
		l.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no log line with %q in %v", part, l.lines)
}

func TestPrefetchWarmsTheCache(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	t.Setenv(modelserve.EnvHFEndpoint, server.URL)
	weights := []byte(strings.Repeat("prefetched weights", 2000))
	shard := hub.add("org/model", revisionA, "model.safetensors", weights)
	other := hub.add("org/model", revisionA, "model.onnx", []byte(strings.Repeat("onnx", 100)))
	config := hub.add("org/model", revisionA, "config.json", []byte(`{"layers": 2}`))
	tokenizer := hub.add("org/model", revisionA, "tokenizer/tokenizer.json", []byte(`{"vocab": []}`))
	hub.listings["org/model@main"] = fmt.Sprintf(`{"sha": %q, "siblings": [
		{"rfilename": "config.json", "size": %d},
		{"rfilename": "tokenizer/tokenizer.json", "size": %d},
		{"rfilename": "model.safetensors", "size": %d, "lfs": {"sha256": %q, "size": %d}},
		{"rfilename": "model.onnx", "size": %d, "lfs": {"sha256": %q, "size": %d}}]}`,
		revisionA, config.Size, tokenizer.Size, shard.Size, shard.SHA256, shard.Size, other.Size, other.SHA256, other.Size)
	record := &logs{}
	cache := New(t.TempDir(), 1<<30, record.logf)
	hints, err := ParseHints("org/model@main:*.safetensors")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	prefetcher := StartPrefetch(ctx, cache, hints, 0)
	record.wait(t, "prefetched org/model@"+revisionA)
	cancel()
	<-prefetcher.Done()
	if hub.downloads.Load() != 3 || !cache.Holds([]modelserve.ModelFile{shard}) || cache.Holds([]modelserve.ModelFile{other}) {
		t.Fatalf("prefetch: %d downloads", hub.downloads.Load())
	}
	if entries, _ := filepath.Glob(filepath.Join(cache.Root(), stagingFolder, "huggingface", "*", "*", "*")); len(entries) != 0 {
		t.Fatalf("the staging folder was kept: %v", entries)
	}

	hf := huggingFace(cache, server)
	server.Close()
	config.SHA256, tokenizer.SHA256 = "", ""
	seat := mustPrepare(t, cache, hf, publicModel("org/model", revisionA, shard, config, tokenizer), Access{})
	defer seat.Release()
	if hub.downloads.Load() != 3 || seat.Downloaded != 0 {
		t.Fatalf("the seat downloaded %d bytes: the model was not warm", seat.Downloaded)
	}
}

func TestPrefetchWithinBudget(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	t.Setenv(modelserve.EnvHFEndpoint, server.URL)
	file := hub.add("org/big", revisionA, "model.bin", make([]byte, 64<<10))
	listing := func(repo string) {
		shard := hub.add(repo, revisionA, "model.bin", []byte(repo+strings.Repeat("x", 20<<10)))
		hub.listings[repo+"@"+revisionA] = fmt.Sprintf(`{"sha": %q, "siblings": [{"rfilename": "model.bin", "size": %d, "lfs": {"sha256": %q, "size": %d}}]}`,
			revisionA, shard.Size, shard.SHA256, shard.Size)
	}
	listing("org/one")
	listing("org/two")
	record := &logs{}
	cache := New(t.TempDir(), 32<<10, record.logf)
	hints, _ := ParseHints("org/one@" + revisionA + ",org/two@" + revisionA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prefetcher := StartPrefetch(ctx, cache, hints, 0)
	record.wait(t, "prefetched org/one")
	record.wait(t, "the prefetch hints together take")
	if prefetcher.Enqueue(modelserve.ModelSource{Source: "beam-hub", Endpoint: "https://hub.example", Repo: "org/big",
		Revision: revisionA, Files: []modelserve.ModelFile{file}}) {
		t.Fatal("a Beam Hub model was queued for prefetch")
	}
	if !prefetcher.Enqueue(publicModel("org/big", revisionA, file)) {
		t.Fatal("the model was not queued")
	}
	record.wait(t, "more than the cache's")
	if hub.downloads.Load() != 1 {
		t.Fatalf("%d downloads: a model over the budget was downloaded", hub.downloads.Load())
	}
}

func TestPrefetchRetries(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	t.Setenv(modelserve.EnvHFEndpoint, server.URL)
	saved := prefetchRetry
	prefetchRetry = 10 * time.Millisecond
	defer func() { prefetchRetry = saved }()
	shard := hub.add("org/late", revisionA, "model.bin", []byte("late weights"))
	record := &logs{}
	cache := New(t.TempDir(), 1<<20, record.logf)
	hints, _ := ParseHints("org/late@" + revisionA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub.mu.Lock()
	hub.listings["org/late@"+revisionA] = "not json"
	hub.mu.Unlock()
	StartPrefetch(ctx, cache, hints, 0)
	record.wait(t, "tried again in")
	hub.mu.Lock()
	hub.listings["org/late@"+revisionA] = fmt.Sprintf(`{"sha": %q, "siblings": [{"rfilename": "model.bin", "size": %d, "lfs": {"sha256": %q, "size": %d}}]}`,
		revisionA, shard.Size, shard.SHA256, shard.Size)
	hub.mu.Unlock()
	record.wait(t, "prefetched org/late")
}

func TestPrefetchBandwidth(t *testing.T) {
	body := &throttledBody{ReadCloser: io.NopCloser(bytes.NewReader(make([]byte, 100_000))), limiter: newRateLimiter(200_000),
		ctx: context.Background()}
	started := time.Now()
	read, err := io.Copy(io.Discard, body)
	if err != nil || read != 100_000 {
		t.Fatalf("read %d: %v", read, err)
	}
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Fatalf("100 kB at 200 kB/s took %s", elapsed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := &throttledBody{ReadCloser: io.NopCloser(bytes.NewReader(make([]byte, 100_000))), limiter: newRateLimiter(1000), ctx: ctx}
	if _, err := io.Copy(io.Discard, stopped); err == nil {
		t.Fatal("a cancelled prefetch kept reading")
	}
}
