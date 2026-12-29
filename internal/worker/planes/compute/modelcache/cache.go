package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

const (
	blobsFolder    = ".blobs"
	usesFolder     = ".uses"
	indexFolder    = ".index"
	locksFolder    = ".locks"
	stagingFolder  = ".prefetch"
	verifiedFolder = ".verified"
	publicScope    = "public"
	privateFolder  = "private"
)

var (
	digestPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	revisionPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

type Cache struct {
	root string

	budget int64

	logf func(string, ...any)

	Referenced func() []string

	background sync.WaitGroup
}

func New(root string, budget int64, logf func(string, ...any)) *Cache {
	return &Cache{root: filepath.Clean(root), budget: max(budget, 0), logf: logf}
}

func (c *Cache) Root() string { return c.root }

func (c *Cache) log(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
	}
}

type Access struct {
	HubKey string
}

func (access Access) Private() bool { return access.HubKey != "" }

func scope(source modelserve.ModelSource, access Access) string {
	if !access.Private() {
		return publicScope
	}
	digest := sha256.Sum256([]byte(source.Source + "\n" + strings.TrimRight(strings.ToLower(source.Endpoint), "/") + "\n" + source.Repo))
	return privateFolder + "/" + hex.EncodeToString(digest[:16])
}

func (c *Cache) blobPath(scope, digest string) string {
	return filepath.Join(c.root, blobsFolder, filepath.FromSlash(scope), digest)
}

type Prepared struct {
	Directory string

	Linked     int
	Downloaded int64

	Release func()
}

func (c *Cache) Prepare(ctx context.Context, hf *modelserve.HuggingFace, source modelserve.ModelSource, access Access,
	progress modelserve.Progress) (Prepared, error) {
	directory, hub, err := c.revision(hf, source, access)
	if err != nil {
		return Prepared{}, err
	}
	if access.Private() {

		if err := authorize(ctx, hf, hub, source); err != nil {
			return Prepared{}, err
		}
	}
	release, err := c.lease(ctx, directory, false)
	if err != nil {
		return Prepared{}, err
	}
	prepared, err := c.prepareLocked(ctx, hf, hub, directory, source, access, progress)
	if err != nil {
		release()
		return Prepared{}, err
	}
	prepared.Release = release
	return prepared, nil
}

func (c *Cache) prepareLocked(ctx context.Context, hf *modelserve.HuggingFace, hub modelserve.Hub, directory string,
	source modelserve.ModelSource, access Access, progress modelserve.Progress) (Prepared, error) {
	unlock, err := serve.LockServeKey(ctx, filepath.Join(c.root, locksFolder), directory, true)
	if err != nil {
		return Prepared{}, err
	}
	defer unlock()
	blobs := scope(source, access)
	name := c.name(source, access)
	if err := c.check(ctx, directory, source.Files, blobs, name); err != nil {
		return Prepared{}, err
	}
	linked, err := c.materialize(ctx, directory, source.Files, blobs, nil)
	if err != nil {
		return Prepared{}, err
	}
	missing := missingFiles(directory, source.Files)
	downloaded := int64(0)
	for _, file := range missing {
		downloaded += file.Size
	}
	if _, err := hf.Download(ctx, hub, source.Repo, source.Revision, source.Files, progress); err != nil {
		return Prepared{}, err
	}
	if err := ctx.Err(); err != nil {
		return Prepared{}, err
	}

	fresh := map[string]bool{}
	for _, file := range missing {
		fresh[file.Path] = true
	}
	if deferred := c.ingest(directory, source.Files, blobs, fresh, name); len(deferred) > 0 {
		c.background.Add(1)
		go c.adopt(directory, deferred, blobs, name)
	}
	c.touch(directory, source, access.Private())
	return Prepared{Directory: directory, Linked: linked, Downloaded: downloaded}, nil
}

func (c *Cache) name(source modelserve.ModelSource, access Access) string {
	if access.Private() {
		return "a private model (" + strings.TrimPrefix(scope(source, access), privateFolder+"/")[:8] + ")"
	}
	return source.Repo + "@" + source.Revision
}

func (c *Cache) Wait() { c.background.Wait() }

func (c *Cache) revision(hf *modelserve.HuggingFace, source modelserve.ModelSource, access Access) (string, modelserve.Hub, error) {
	invalid := func(format string, args ...any) error {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: fmt.Sprintf(format, args...)}
	}
	if !repoPattern.MatchString(source.Repo) || !revisionPattern.MatchString(source.Revision) {
		return "", modelserve.Hub{}, invalid("model repo or revision is invalid")
	}
	for _, file := range source.Files {
		if !safePath(file.Path) {
			return "", modelserve.Hub{}, invalid("model file %q is invalid", file.Path)
		}
	}
	hub := modelserve.HubOf(source)
	if access.Private() {
		if source.Source != "beam-hub" {
			return "", modelserve.Hub{}, &modelserve.Error{Code: modelserve.CodeForbidden, Message: "a private model is a Beam Hub repository"}
		}
		hub.Token = access.HubKey
	}
	if filepath.Clean(hf.Directory) != c.root {
		return "", modelserve.Hub{}, errors.New("the downloader does not use this model cache")
	}
	directory := hf.ModelDirectory(hub, source.Repo, source.Revision)
	if relative, err := filepath.Rel(c.root, directory); err != nil || !filepath.IsLocal(relative) || strings.HasPrefix(relative, ".") {
		return "", modelserve.Hub{}, invalid("model folder %s is outside the model cache", directory)
	}
	return directory, hub, nil
}

func safePath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") || path.Clean(value) != value {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
