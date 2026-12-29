package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

const minDefaultBudget = 1 << 30

func DefaultBudget(size, free, cached, scratch int64) int64 {
	usable := max(0, free+cached-size/20)
	return max(usable-scratch, min(minDefaultBudget, usable))
}

type entry struct {
	Directory string    `json:"directory"`
	Source    string    `json:"source,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	Revision  string    `json:"revision,omitempty"`
	Private   bool      `json:"private,omitempty"`
	LastUsed  time.Time `json:"last_used"`

	key     string
	adopted bool
}

func indexKey(relative string) string {
	digest := sha256.Sum256([]byte(relative))
	return hex.EncodeToString(digest[:16])
}

func (c *Cache) touch(directory string, source modelserve.ModelSource, private bool) {
	relative, err := filepath.Rel(c.root, directory)
	if err != nil {
		return
	}
	relative = filepath.ToSlash(relative)
	record := entry{Directory: relative, Source: source.Source, Repo: source.Repo, Revision: source.Revision,
		Private: private, LastUsed: time.Now().UTC()}
	encoded, err := json.Marshal(record)
	if err != nil {
		return
	}
	folder := filepath.Join(c.root, indexFolder)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		c.log("model cache: index %s: %v", relative, err)
		return
	}
	name := filepath.Join(folder, indexKey(relative)+".json")
	temporary, err := os.CreateTemp(folder, ".entry-*")
	if err != nil {
		c.log("model cache: index %s: %v", relative, err)
		return
	}
	_, writeErr := temporary.Write(encoded)
	closeErr := temporary.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(temporary.Name())
		c.log("model cache: index %s: %v", relative, err)
		return
	}
	if err := os.Rename(temporary.Name(), name); err != nil {
		_ = os.Remove(temporary.Name())
		c.log("model cache: index %s: %v", relative, err)
	}
}

var revisionPatterns = []string{"huggingface/*/*/*", "beam-hub/*/*/*", "beam-hub/*/" + privateFolder + "/*/*"}

func (c *Cache) entries() []entry {
	indexed := map[string]entry{}
	files, _ := filepath.Glob(filepath.Join(c.root, indexFolder, "*.json"))
	for _, name := range files {
		data, err := os.ReadFile(name)
		var record entry
		if err != nil || json.Unmarshal(data, &record) != nil || !filepath.IsLocal(filepath.FromSlash(record.Directory)) {
			_ = os.Remove(name)
			continue
		}
		record.key = strings.TrimSuffix(filepath.Base(name), ".json")
		if info, err := os.Lstat(filepath.Join(c.root, filepath.FromSlash(record.Directory))); err != nil || !info.IsDir() {
			_ = os.Remove(name)
			continue
		}
		indexed[record.Directory] = record
	}
	var all []entry
	seen := map[string]bool{}
	for _, pattern := range revisionPatterns {
		folders, _ := filepath.Glob(filepath.Join(c.root, filepath.FromSlash(pattern)))
		for _, folder := range folders {
			relative, err := filepath.Rel(c.root, folder)
			if err != nil {
				continue
			}
			relative = filepath.ToSlash(relative)
			parts := strings.Split(relative, "/")
			repo := parts[len(parts)-2]
			info, err := os.Lstat(folder)
			if seen[relative] || err != nil || !info.IsDir() || !strings.Contains(repo, "--") || !revisionPattern.MatchString(parts[len(parts)-1]) {
				continue
			}
			seen[relative] = true
			if record, ok := indexed[relative]; ok {
				all = append(all, record)
				continue
			}
			all = append(all, entry{Directory: relative, Source: parts[0], Private: len(parts) == 5,
				LastUsed: info.ModTime().UTC(), key: indexKey(relative), adopted: true})
		}
	}
	return all
}

var bookkeeping = map[string]bool{usesFolder: true, locksFolder: true, indexFolder: true, verifiedFolder: true, stagingFolder: true}

func (c *Cache) Usage() int64 {
	seen := map[[2]uint64]bool{}
	total := int64(0)
	_ = filepath.WalkDir(c.root, func(name string, item fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if item.IsDir() && filepath.Dir(name) == c.root && bookkeeping[item.Name()] {
			return filepath.SkipDir
		}
		if !item.Type().IsRegular() || strings.Contains(item.Name(), linkSuffix) {
			return nil
		}
		info, err := item.Info()
		if err != nil {
			return nil
		}
		if dev, ino, ok := fileID(info); ok {
			if seen[[2]uint64{dev, ino}] {
				return nil
			}
			seen[[2]uint64{dev, ino}] = true
		}
		total += info.Size()
		return nil
	})
	return total
}

func (c *Cache) Evict(ctx context.Context) []string {
	return c.evict(ctx, 0, nil)
}

func (c *Cache) evict(ctx context.Context, extra int64, keep map[string]bool) []string {
	unlock, err := serve.LockServeKey(ctx, filepath.Join(c.root, locksFolder), "model-cache-eviction", false)
	if err != nil {
		return nil
	}
	defer unlock()
	c.tidy(ctx)
	if c.budget <= 0 || c.Usage()+extra <= c.budget {
		return nil
	}
	c.collectBlobs()
	usage := c.Usage()
	protected := map[string]bool{}
	for folder := range keep {
		protected[filepath.Clean(folder)] = true
	}
	if c.Referenced != nil {
		for _, folder := range c.Referenced() {
			protected[filepath.Clean(folder)] = true
		}
	}
	entries := c.entries()
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].LastUsed.Before(entries[j].LastUsed) })
	var removed []string
	for _, record := range entries {
		if usage+extra <= c.budget || ctx.Err() != nil {
			break
		}
		if protected[filepath.Join(c.root, filepath.FromSlash(record.Directory))] || !c.remove(ctx, record) {
			continue
		}
		removed = append(removed, record.Directory)
		c.collectBlobs()
		usage = c.Usage()
	}
	if len(removed) > 0 {
		names := make([]string, 0, len(removed))
		for _, folder := range removed {
			names = append(names, redactFolder(folder))
		}
		c.log("model cache: evicted %s, %d MiB of %d MiB used", strings.Join(names, ", "), usage>>20, c.budget>>20)
	}
	if usage+extra > c.budget {
		c.log("model cache: %d MiB used and %d MiB to come, over its %d MiB budget: the rest is in use", usage>>20, extra>>20, c.budget>>20)
	}
	return removed
}

func redactFolder(relative string) string {
	if strings.Contains(relative, "/"+privateFolder+"/") {
		return "a private model (" + indexKey(relative)[:8] + ")"
	}
	return relative
}

func (c *Cache) remove(ctx context.Context, record entry) bool {
	directory := filepath.Join(c.root, filepath.FromSlash(record.Directory))
	unlock, err := serve.LockServeKey(ctx, filepath.Join(c.root, locksFolder), directory, false)
	if err != nil {
		return false
	}
	defer unlock()
	release, err := c.lease(ctx, directory, true)
	if err != nil {
		return false
	}
	defer release()
	if err := os.RemoveAll(directory); err != nil {
		c.log("model cache: evict %s: %v", redactFolder(record.Directory), err)
		return false
	}
	_ = os.Remove(filepath.Join(c.root, indexFolder, record.key+".json"))

	_ = os.Remove(c.leasePath(directory))
	return true
}

func (c *Cache) collectBlobs() {
	used := map[[2]uint64]bool{}
	known := true
	_ = filepath.WalkDir(c.root, func(name string, item fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if item.IsDir() && filepath.Dir(name) == c.root && item.Name() != stagingFolder && strings.HasPrefix(item.Name(), ".") {
			return filepath.SkipDir
		}
		if !item.Type().IsRegular() {
			return nil
		}
		info, err := item.Info()
		if err != nil {
			return nil
		}
		dev, ino, ok := fileID(info)
		known = known && ok
		used[[2]uint64{dev, ino}] = true
		return nil
	})
	if !known {
		return
	}
	_ = filepath.WalkDir(filepath.Join(c.root, blobsFolder), func(name string, item fs.DirEntry, err error) error {
		if err != nil || !item.Type().IsRegular() {
			return nil
		}
		info, err := item.Info()
		if err != nil {
			return nil
		}
		if dev, ino, ok := fileID(info); ok && !used[[2]uint64{dev, ino}] {
			relative, _ := filepath.Rel(filepath.Join(c.root, blobsFolder), name)
			c.dropBlob(filepath.ToSlash(filepath.Dir(relative)), filepath.Base(name))
		}
		return nil
	})
}

const tidyAge = 10 * time.Minute

func (c *Cache) tidy(ctx context.Context) {
	cutoff := time.Now().Add(-tidyAge)
	_ = filepath.WalkDir(c.root, func(name string, item fs.DirEntry, err error) error {
		if err != nil || item.IsDir() || !strings.Contains(item.Name(), linkSuffix) {
			return nil
		}
		if info, err := item.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(name)
		}
		return nil
	})
	if unlock, err := serve.LockServeKey(ctx, filepath.Join(c.root, locksFolder), prefetchLock, false); err == nil {
		_ = os.RemoveAll(filepath.Join(c.root, stagingFolder))
		unlock()
	}
	_ = filepath.WalkDir(filepath.Join(c.root, verifiedFolder), func(name string, item fs.DirEntry, err error) error {
		if err != nil || item.IsDir() {
			return nil
		}
		relative, _ := filepath.Rel(filepath.Join(c.root, verifiedFolder), name)
		if _, err := os.Lstat(filepath.Join(c.root, blobsFolder, relative)); err != nil {
			_ = os.Remove(name)
		}
		return nil
	})
}

type Summary struct {
	Bytes       int64 `json:"bytes"`
	BudgetBytes int64 `json:"budget_bytes,omitempty"`

	Digests []string `json:"digests"`
}

func (c *Cache) Summarize() Summary {
	summary := Summary{Bytes: c.Usage(), BudgetBytes: c.budget, Digests: []string{}}
	items, _ := os.ReadDir(filepath.Join(c.root, blobsFolder, publicScope))
	for _, item := range items {
		if item.Type().IsRegular() && digestPattern.MatchString(item.Name()) {
			summary.Digests = append(summary.Digests, item.Name())
		}
	}
	sort.Strings(summary.Digests)
	return summary
}

func (c *Cache) Holds(files []modelserve.ModelFile) bool {
	for _, file := range files {
		if !digestPattern.MatchString(file.SHA256) {
			continue
		}
		info, err := os.Lstat(c.blobPath(publicScope, file.SHA256))
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return false
		}
	}
	return true
}
