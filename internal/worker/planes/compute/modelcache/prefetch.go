package modelcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

const (
	maxListingBytes = 16 << 20

	maxPrefetchFiles = 1024

	prefetchQueue = 64

	maxPlainFileBytes = 64 << 20
)

type Hint struct {
	Repo     string
	Revision string
	Globs    []string
}

func (hint Hint) String() string {
	value := hint.Repo + "@" + hint.Revision
	if len(hint.Globs) > 0 {
		value += ":" + strings.Join(hint.Globs, "|")
	}
	return value
}

var branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func ParseHints(value string) ([]Hint, error) {
	var hints []Hint
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		model, globs, _ := strings.Cut(item, ":")
		repo, revision, found := strings.Cut(model, "@")
		if !found || !repoPattern.MatchString(repo) || !branchPattern.MatchString(revision) {
			return nil, fmt.Errorf("prefetch %q: want <org>/<name>@<revision>[:<glob>|<glob>]", item)
		}
		hint := Hint{Repo: repo, Revision: revision}
		for _, glob := range strings.Split(globs, "|") {
			if glob = strings.TrimSpace(glob); glob == "" {
				continue
			}
			if _, err := path.Match(glob, ""); err != nil {
				return nil, fmt.Errorf("prefetch %q: glob %q: %v", item, glob, err)
			}
			hint.Globs = append(hint.Globs, glob)
		}
		hints = append(hints, hint)
	}
	return hints, nil
}

type Prefetcher struct {
	cache *Cache

	hf    *modelserve.HuggingFace
	queue chan modelserve.ModelSource
	hints chan Hint
	done  chan struct{}

	mu      sync.Mutex
	pending map[string]bool

	kept     map[string]bool
	hinted   map[string]int64
	attempts map[string]int
}

const (
	prefetchLock = "model-cache-prefetch"

	prefetchAttempts = 6
)

var prefetchRetry = time.Minute

type permanent struct{ error }

func StartPrefetch(ctx context.Context, cache *Cache, hints []Hint, bytesPerSecond int64) *Prefetcher {
	hf := modelserve.NewHuggingFace(filepath.Join(cache.root, stagingFolder))
	hf.HubOrigins = nil
	if bytesPerSecond > 0 {
		base := hf.Client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		client := *hf.Client
		client.Transport = &throttledTransport{base: base, limiter: newRateLimiter(bytesPerSecond)}
		hf.Client = &client
	}
	prefetcher := &Prefetcher{cache: cache, hf: hf, queue: make(chan modelserve.ModelSource, prefetchQueue),
		hints: make(chan Hint, len(hints)), done: make(chan struct{}), pending: map[string]bool{},
		kept: map[string]bool{}, hinted: map[string]int64{}, attempts: map[string]int{}}
	for _, hint := range hints {
		prefetcher.hints <- hint
	}
	go prefetcher.run(ctx)
	return prefetcher
}

func (p *Prefetcher) Done() <-chan struct{} { return p.done }

func (p *Prefetcher) Enqueue(source modelserve.ModelSource) bool {
	if source.Source != "huggingface" || source.Endpoint != "" || source.Base != nil {
		return false
	}
	key := source.Repo + "@" + source.Revision
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending[key] {
		return false
	}
	select {
	case p.queue <- source:
		p.pending[key] = true
		return true
	default:
		return false
	}
}

func (p *Prefetcher) run(ctx context.Context) {
	defer close(p.done)
	for {
		select {
		case <-ctx.Done():
			return
		case hint := <-p.hints:
			source, err := p.list(ctx, hint)
			if err == nil {
				err = p.withinHints(hint, source)
			}
			if err == nil {
				err = p.prefetch(ctx, source)
			}
			if err != nil && ctx.Err() == nil {
				p.retry(ctx, hint, err)
			}
		case source := <-p.queue:
			if err := p.prefetch(ctx, source); err != nil && ctx.Err() == nil {
				p.cache.log("model cache: prefetch %s@%s: %v", source.Repo, source.Revision, err)
			}
			p.mu.Lock()
			delete(p.pending, source.Repo+"@"+source.Revision)
			p.mu.Unlock()
		}
	}
}

func (p *Prefetcher) retry(ctx context.Context, hint Hint, err error) {
	key := hint.String()
	p.attempts[key]++
	attempt := p.attempts[key]
	var final permanent
	if errors.As(err, &final) || attempt >= prefetchAttempts {
		p.cache.log("model cache: prefetch %s: %v (given up)", hint, err)
		return
	}
	wait := min(prefetchRetry<<(attempt-1), time.Hour)
	p.cache.log("model cache: prefetch %s: %v (tried again in %s)", hint, err, wait)
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			select {
			case p.hints <- hint:
			case <-ctx.Done():
			}
		}
	}()
}

func (p *Prefetcher) withinHints(hint Hint, source modelserve.ModelSource) error {
	added := map[string]int64{}
	total := int64(0)
	for _, size := range p.hinted {
		total += size
	}
	for _, file := range source.Files {
		key := file.SHA256
		if key == "" {
			key = source.Repo + "@" + source.Revision + "/" + file.Path
		}
		if _, counted := p.hinted[key]; !counted {
			added[key] = file.Size
			total += file.Size
		}
	}
	if budget := p.cache.budget; budget > 0 && total > budget {
		return permanent{fmt.Errorf("the prefetch hints together take %d MiB, more than the cache's %d MiB budget: %s is left out", total>>20, budget>>20, hint)}
	}
	for key, size := range added {
		p.hinted[key] = size
	}
	return nil
}

func (p *Prefetcher) prefetch(ctx context.Context, source modelserve.ModelSource) error {
	started := time.Now()
	fetched, err := p.fetch(ctx, source)
	if err != nil {
		return err
	}
	p.cache.log("model cache: prefetched %s@%s, %d files (%d MiB downloaded) in %s", source.Repo, source.Revision,
		len(source.Files), fetched>>20, time.Since(started).Round(time.Second))
	return nil
}

func (p *Prefetcher) fetch(ctx context.Context, source modelserve.ModelSource) (int64, error) {
	if !repoPattern.MatchString(source.Repo) || !revisionPattern.MatchString(source.Revision) || len(source.Files) == 0 {
		return 0, permanent{errors.New("a prefetch names a repository at a commit with its files")}
	}
	hub := modelserve.HubOf(source)
	seats := &modelserve.HuggingFace{Directory: p.cache.root, Endpoint: p.hf.Endpoint}
	directory := seats.ModelDirectory(hub, source.Repo, source.Revision)
	total, missing := int64(0), int64(0)
	for _, file := range source.Files {
		if !safePath(file.Path) || file.Size < 0 || (file.SHA256 != "" && !digestPattern.MatchString(file.SHA256)) {
			return 0, permanent{fmt.Errorf("file %q is invalid", file.Path)}
		}
		total += file.Size
		if file.SHA256 == "" || !p.cache.Holds([]modelserve.ModelFile{file}) {
			missing += file.Size
		}
	}
	if budget := p.cache.budget; budget > 0 && total > budget {
		return 0, permanent{fmt.Errorf("the model takes %d MiB, more than the cache's %d MiB budget", total>>20, budget>>20)}
	}
	p.mu.Lock()
	keep := maps.Clone(p.kept)
	p.mu.Unlock()
	p.cache.evict(ctx, missing, keep)
	if budget := p.cache.budget; budget > 0 && p.cache.Usage()+missing > budget {
		return 0, fmt.Errorf("the model needs %d MiB more and the cache's %d MiB budget is in use", missing>>20, budget>>20)
	}
	unlockStaging, err := serve.LockServeKey(ctx, filepath.Join(p.cache.root, locksFolder), prefetchLock, true)
	if err != nil {
		return 0, err
	}
	defer unlockStaging()
	staging := p.hf.ModelDirectory(hub, source.Repo, source.Revision)
	defer os.RemoveAll(staging)
	layout := make([]modelserve.ModelFile, 0, len(source.Files))
	trusted := map[string]bool{}
	fetched := int64(0)
	name := source.Repo + "@" + source.Revision
	for _, file := range source.Files {
		if file.SHA256 != "" && p.cache.Holds([]modelserve.ModelFile{file}) {
			layout = append(layout, file)
			continue
		}
		if _, err := p.hf.Download(ctx, hub, source.Repo, source.Revision, []modelserve.ModelFile{file}, nil); err != nil {
			return fetched, err
		}
		fetched += file.Size
		target := filepath.Join(staging, filepath.FromSlash(file.Path))
		if file.SHA256 == "" {

			sum, err := hashFile(ctx, target)
			if err != nil {
				return fetched, err
			}
			file.SHA256 = sum
			if err := os.WriteFile(target+".sha256", []byte(sum+"\n"), 0o600); err != nil {
				return fetched, err
			}
		}
		p.cache.ingest(staging, []modelserve.ModelFile{file}, publicScope, map[string]bool{file.Path: true}, name)
		if !p.cache.Holds([]modelserve.ModelFile{file}) {
			return fetched, fmt.Errorf("%s could not be kept in the cache", file.Path)
		}
		trusted[file.SHA256] = true
		layout = append(layout, file)
	}

	unlock, err := serve.LockServeKey(ctx, filepath.Join(p.cache.root, locksFolder), directory, true)
	if err != nil {
		return fetched, err
	}
	defer unlock()
	if _, err := p.cache.materialize(ctx, directory, layout, publicScope, trusted); err != nil {
		return fetched, err
	}
	if left := missingFiles(directory, layout); len(left) > 0 {
		return fetched, fmt.Errorf("%d files could not be laid out (a blob was collected meanwhile)", len(left))
	}
	p.cache.touch(directory, source, false)
	p.mu.Lock()
	p.kept[directory] = true
	p.mu.Unlock()
	return fetched, nil
}

type listing struct {
	SHA      string `json:"sha"`
	Siblings []struct {
		Name string `json:"rfilename"`
		Size int64  `json:"size"`
		LFS  *struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"lfs"`
	} `json:"siblings"`
}

func (p *Prefetcher) list(ctx context.Context, hint Hint) (modelserve.ModelSource, error) {
	address := fmt.Sprintf("%s/api/models/%s/revision/%s?blobs=true", p.hf.Endpoint, hint.Repo, url.PathEscape(hint.Revision))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return modelserve.ModelSource{}, err
	}
	request.Header.Set("User-Agent", "beam-agent")
	client := *p.hf.Client
	client.Timeout = time.Minute
	response, err := client.Do(request)
	if err != nil {
		return modelserve.ModelSource{}, errors.New(redact(err))
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
		return modelserve.ModelSource{}, permanent{fmt.Errorf("the Hub answers HTTP %d for its listing (a private or gated model is never prefetched)", response.StatusCode)}
	}
	if response.StatusCode != http.StatusOK {
		return modelserve.ModelSource{}, fmt.Errorf("the Hub answers HTTP %d for its listing (a private or gated model is never prefetched)", response.StatusCode)
	}
	var listed listing
	if err := json.NewDecoder(io.LimitReader(response.Body, maxListingBytes)).Decode(&listed); err != nil {
		return modelserve.ModelSource{}, fmt.Errorf("read the listing: %v", err)
	}
	revision := hint.Revision
	if revisionPattern.MatchString(listed.SHA) {
		revision = listed.SHA
	}
	if !revisionPattern.MatchString(revision) {
		return modelserve.ModelSource{}, errors.New("the listing names no commit")
	}
	source := modelserve.ModelSource{Source: "huggingface", Repo: hint.Repo, Revision: revision}
	weights := 0
	for _, sibling := range listed.Siblings {
		if !safePath(sibling.Name) {
			continue
		}
		if sibling.LFS == nil {

			if sibling.Size >= 0 && sibling.Size <= maxPlainFileBytes {
				source.Files = append(source.Files, modelserve.ModelFile{Path: sibling.Name, Size: sibling.Size})
			}
			continue
		}
		if !digestPattern.MatchString(sibling.LFS.SHA256) || !matches(hint.Globs, sibling.Name) {
			continue
		}
		source.Files = append(source.Files, modelserve.ModelFile{Path: sibling.Name, Size: sibling.LFS.Size, SHA256: sibling.LFS.SHA256})
		weights++
	}
	if weights == 0 {
		return modelserve.ModelSource{}, permanent{errors.New("no file with a published sha256 matches")}
	}
	if len(source.Files) > maxPrefetchFiles {
		return modelserve.ModelSource{}, fmt.Errorf("%d files, more than %d", len(source.Files), maxPrefetchFiles)
	}
	return source, nil
}

func matches(globs []string, name string) bool {
	if len(globs) == 0 {
		return true
	}
	for _, glob := range globs {
		if ok, _ := path.Match(glob, name); ok {
			return true
		}
	}
	return false
}
