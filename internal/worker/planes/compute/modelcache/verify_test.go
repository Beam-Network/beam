package modelcache

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func damage(t *testing.T, name string, when *time.Time) {
	t.Helper()
	if err := os.Chmod(name, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("X"), 0); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if err := os.Chmod(name, 0o444); err != nil {
		t.Fatal(err)
	}
	if when != nil {
		if err := os.Chtimes(name, *when, *when); err != nil {
			t.Fatal(err)
		}
	} else {
		later := time.Now().Add(time.Minute)
		_ = os.Chtimes(name, later, later)
	}
}

func TestDigestVerification(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := New(t.TempDir(), 0, t.Logf)
	hf := huggingFace(cache, server)
	weights := []byte(strings.Repeat("w", 4096))
	source := publicModel("org/model", revisionA, hub.add("org/model", revisionA, "model.safetensors", weights))

	hub.corrupt["model.safetensors"] = true
	if _, err := cache.Prepare(context.Background(), hf, source, Access{}, nil); err == nil {
		t.Fatal("a corrupt download was accepted")
	}
	if cache.Holds(source.Files) || len(cache.Summarize().Digests) != 0 {
		t.Fatal("a corrupt download became a blob")
	}
	hub.corrupt["model.safetensors"] = false
	first := mustPrepare(t, cache, hf, source, Access{})
	first.Release()
	if hub.downloads.Load() != 2 {
		t.Fatalf("%d downloads", hub.downloads.Load())
	}

	blob := cache.blobPath(publicScope, digestOf(weights))
	damage(t, blob, nil)
	second := mustPrepare(t, cache, hf, source, Access{})
	second.Release()
	content, _ := os.ReadFile(filepath.Join(second.Directory, "model.safetensors"))
	if hub.downloads.Load() != 3 || digestOf(content) != digestOf(weights) || second.Downloaded != int64(len(weights)) {
		t.Fatalf("the damaged copy was not downloaded again: %d downloads", hub.downloads.Load())
	}

	info, _ := os.Stat(blob)
	when := info.ModTime()
	damage(t, blob, &when)
	other := publicModel("org/model", revisionB, hub.add("org/model", revisionB, "model.safetensors", weights))
	third := mustPrepare(t, cache, hf, other, Access{})
	third.Release()
	content, _ = os.ReadFile(filepath.Join(third.Directory, "model.safetensors"))
	if third.Linked != 0 || hub.downloads.Load() != 4 || digestOf(content) != digestOf(weights) {
		t.Fatalf("a damaged blob entered a new folder: %d linked, %d downloads", third.Linked, hub.downloads.Load())
	}
}

func TestOlderFoldersAreCheckedInTheBackground(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := New(t.TempDir(), 0, t.Logf)
	hf := huggingFace(cache, server)
	good := []byte(strings.Repeat("g", 4096))
	bad := []byte(strings.Repeat("b", 4096))
	source := publicModel("org/model", revisionA, hub.add("org/model", revisionA, "good.bin", good),
		hub.add("org/model", revisionA, "bad.bin", bad))
	directory := cache.folder(hf, source, Access{})
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct {
		name    string
		content []byte
		digest  string
	}{{"good.bin", good, digestOf(good)}, {"bad.bin", append([]byte("B"), bad[1:]...), digestOf(bad)}} {
		target := filepath.Join(directory, file.name)
		if err := os.WriteFile(target, file.content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target+".sha256", []byte(file.digest+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := mustPrepare(t, cache, hf, source, Access{})
	cache.Wait()
	first.Release()
	if hub.downloads.Load() != 0 || first.Downloaded != 0 {
		t.Fatalf("the older folder was downloaded at start: %d", hub.downloads.Load())
	}
	if !cache.Holds(source.Files[:1]) || cache.Holds(source.Files[1:]) {
		t.Fatal("the background check kept the wrong files")
	}
	second := mustPrepare(t, cache, hf, source, Access{})
	second.Release()
	content, _ := os.ReadFile(filepath.Join(directory, "bad.bin"))
	if hub.downloads.Load() != 1 || digestOf(content) != digestOf(bad) || !cache.Holds(source.Files) {
		t.Fatalf("the damaged older file was not downloaded again: %d downloads", hub.downloads.Load())
	}
}

func TestPrepareStopsWithItsContext(t *testing.T) {
	hub := newFakeHub()
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := New(t.TempDir(), 0, t.Logf)
	hf := huggingFace(cache, server)
	weights := []byte(strings.Repeat("w", 3*hashChunk))
	source := publicModel("org/model", revisionA, hub.add("org/model", revisionA, "model.bin", weights))
	mustPrepare(t, cache, hf, source, Access{}).Release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.Prepare(ctx, hf, source, Access{}, nil); err == nil {
		t.Fatal("a cancelled Prepare succeeded")
	}
	if _, err := hashFile(ctx, cache.blobPath(publicScope, digestOf(weights))); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled hash: %v", err)
	}
}

func TestTidy(t *testing.T) {
	cache := New(t.TempDir(), 1<<30, nil)
	leftover := filepath.Join(cache.Root(), "huggingface", "h", "org--m", revisionA, "model.bin"+linkSuffix+"1-1")
	staged := filepath.Join(cache.Root(), stagingFolder, "huggingface", "h", "org--m", revisionA, "model.bin.partial")
	for _, name := range []string{leftover, staged} {
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, make([]byte, 1000), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if usage := cache.Usage(); usage != 0 {
		t.Fatalf("leftovers count %d bytes", usage)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(leftover, old, old)
	cache.Evict(context.Background())
	for _, name := range []string{leftover, staged} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was kept: %v", name, err)
		}
	}
}
