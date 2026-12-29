package modelserve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	persistCacheEnv = "BEAM_PREDICT_CACHE_DIR"

	containerPersistCache = "/workspace/persist-cache"

	defaultPersistCacheQuota = int64(2) << 30
	persistOwnerFile         = "owner.json"
	persistFilesDir          = "files"
)

var persistKeyPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func persistCacheQuota() int64 {
	value := strings.TrimSpace(os.Getenv(EnvPersistCacheMiB))
	if value == "" {
		return defaultPersistCacheQuota
	}
	mib, err := strconv.ParseInt(value, 10, 64)
	if err != nil || mib < 0 {
		return defaultPersistCacheQuota
	}
	return mib << 20
}

type persistCache struct {
	root  string
	quota int64

	metalPrefix string
	mu          sync.Mutex

	users map[string]int
}

type persistOwner struct {
	Program string   `json:"program"`
	Models  []string `json:"models"`
}

func persistKey(scope, runtime, programSHA256 string, models ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{"beam-serve-persist-cache/v1", scope, runtime, programSHA256}, models...), "\x00")))
	return hex.EncodeToString(sum[:])
}

func modelIdentity(source ModelSource, model resolvedModel) string {
	identity := source.Source + "\x00" + model.readPath()
	if model.sha256 != "" {
		identity += "\x00" + strings.ToLower(strings.TrimPrefix(model.sha256, "sha256:"))
	}
	return identity
}

func (cache *persistCache) prepare(key string, owner persistOwner) (string, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	inUse := map[string]bool{}
	for held, count := range cache.users {
		if count > 0 {
			inUse[held] = true
		}
	}
	if err := os.MkdirAll(cache.root, 0o700); err != nil {
		return "", err
	}
	dir := filepath.Join(cache.root, key)
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		_ = os.Remove(dir)
	}
	files := filepath.Join(dir, persistFilesDir)
	if err := os.MkdirAll(files, 0o700); err != nil {
		return "", err
	}
	if info, err := os.Lstat(files); err != nil || !info.IsDir() {
		return "", failf(CodeRuntimeUnavailable, true, "the program's cache folder is not a folder")
	}
	for _, folder := range []string{cache.root, dir, files} {
		if err := os.Chmod(folder, 0o700); err != nil {
			return "", err
		}
	}
	if !inUse[key] {

		removeLinks(files)
	}
	data, _ := json.Marshal(owner)
	if err := os.WriteFile(filepath.Join(dir, persistOwnerFile), data, 0o600); err != nil {
		return "", err
	}

	now := time.Now()
	_ = os.Chtimes(filepath.Join(dir, persistOwnerFile), now, now)
	cache.sweep(key, inUse)
	if cache.users == nil {
		cache.users = map[string]int{}
	}
	cache.users[key]++
	return files, nil
}

func (cache *persistCache) metalCache(key string, executables []string) (metalCache, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return keptMetalCache(keptMetalSuffix(cache.metalPrefix, key), cache.users[key] > 1, executables)
}

func (cache *persistCache) metalFolders(key string) []string {
	if cache.metalPrefix == "" || runtime.GOOS != "darwin" {
		return nil
	}
	folders := []string{}
	for _, root := range []string{darwinUserCacheDir(), darwinUserTempDir()} {
		if root != "" {
			folders = append(folders, filepath.Join(root, keptMetalSuffix(cache.metalPrefix, key)))
		}
	}
	return folders
}

func (cache *persistCache) drop(key string) error {
	for _, folder := range cache.metalFolders(key) {
		_ = removeTree(folder)
	}
	return removeTree(filepath.Join(cache.root, key))
}

func (cache *persistCache) removeOrphanMetal(keys map[string]bool) {
	if cache.metalPrefix == "" || runtime.GOOS != "darwin" {
		return
	}
	kept := map[string]bool{}
	for key := range keys {
		kept[keptMetalSuffix(cache.metalPrefix, key)] = true
	}
	for _, root := range []string{darwinUserCacheDir(), darwinUserTempDir()} {
		if root == "" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(root, cache.metalPrefix+"p*"))
		for _, match := range matches {
			name := filepath.Base(match)
			if keptMetalPattern.MatchString(strings.TrimPrefix(name, cache.metalPrefix)) && !kept[name] {
				_ = removeTree(match)
			}
		}
	}
}

func (cache *persistCache) release(key string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.users[key] > 1 {
		cache.users[key]--
		return
	}
	delete(cache.users, key)
}

type persistEntry struct {
	key      string
	size     int64
	lastUsed time.Time
}

func (cache *persistCache) sweep(current string, inUse map[string]bool) {
	entries, err := os.ReadDir(cache.root)
	if err != nil {
		return
	}
	kept := func(key string) bool { return key == current || inUse[key] }
	folders := []persistEntry{}
	present := map[string]bool{}
	total, currentSize := int64(0), int64(0)
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(cache.root, name)
		if !persistKeyPattern.MatchString(name) || !entry.IsDir() {
			_ = os.RemoveAll(path)
			continue
		}
		owner, info, err := readPersistOwner(path)
		if !kept(name) && (err != nil || !owner.present()) {
			_ = cache.drop(name)
			continue
		}
		present[name] = true
		size := treeSize(filepath.Join(path, persistFilesDir))
		for _, folder := range cache.metalFolders(name) {
			size += treeSize(folder)
		}
		total += size
		if name == current {
			currentSize = size
		}
		lastUsed := time.Time{}
		if info != nil {
			lastUsed = info.ModTime()
		}
		folders = append(folders, persistEntry{key: name, size: size, lastUsed: lastUsed})
	}
	cache.removeOrphanMetal(present)
	sort.Slice(folders, func(i, j int) bool { return folders[i].lastUsed.Before(folders[j].lastUsed) })
	for _, folder := range folders {
		if total <= cache.quota {
			return
		}
		if kept(folder.key) {
			continue
		}
		if cache.drop(folder.key) == nil {
			total -= folder.size
		}
	}
	if current != "" && !inUse[current] && currentSize > cache.quota {
		files := filepath.Join(cache.root, current, persistFilesDir)
		_ = removeTree(files)
		_ = os.MkdirAll(files, 0o700)
		for _, folder := range cache.metalFolders(current) {
			_ = removeTree(folder)
		}
	}
}

func readPersistOwner(dir string) (persistOwner, os.FileInfo, error) {
	path := filepath.Join(dir, persistOwnerFile)
	info, err := os.Lstat(path)
	if err != nil {
		return persistOwner{}, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return persistOwner{}, info, os.ErrInvalid
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return persistOwner{}, info, err
	}
	var owner persistOwner
	if err := json.Unmarshal(data, &owner); err != nil {
		return persistOwner{}, info, err
	}
	return owner, info, nil
}

func (owner persistOwner) present() bool {
	if owner.Program == "" || len(owner.Models) == 0 {
		return false
	}
	for _, path := range append([]string{owner.Program}, owner.Models...) {
		if !filepath.IsAbs(path) {
			return false
		}
		if _, err := os.Lstat(path); err != nil {
			return false
		}
	}
	return true
}

func removeLinks(root string) {
	found := []string{}
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if !info.Mode().IsRegular() || hardLinked(info) {
			found = append(found, path)
		}
		return nil
	})
	for _, path := range found {
		_ = os.Remove(path)
	}
}

func treeSize(root string) int64 {
	total := int64(0)
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func removeTree(path string) error {
	_ = filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			if info, err := entry.Info(); err == nil {
				_ = os.Chmod(name, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
	return os.RemoveAll(path)
}
