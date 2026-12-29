package media

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareMediaCacheDirRemovesLeftoverDVRStores(t *testing.T) {
	dir := t.TempDir()
	leftover := filepath.Join(dir, "package", "mwl_msn_1_package-1_g1-e1a1")
	edge := filepath.Join(dir, "edge", "ab")
	for _, folder := range []string{leftover, edge} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(leftover, "seg_17953032221.m4s"), make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareCacheDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "package")); !os.IsNotExist(err) {
		t.Fatalf("the leftover DVR stores are still there: %v", err)
	}
	if _, err := os.Stat(edge); err != nil {
		t.Fatalf("the edge cache was touched: %v", err)
	}
}

func TestPrepareMediaCacheDirCreatesIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "media-cache")
	if err := PrepareCacheDir(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("the cache directory was not created: %v", err)
	}
	if err := PrepareCacheDir(""); err != nil {
		t.Fatalf("no cache directory: %v", err)
	}
}
