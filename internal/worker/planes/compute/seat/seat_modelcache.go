package seat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	seatModelsRecord = "models.json"

	seatModelsLock = "models"
)

var (
	modelCacheGrace  = 10 * time.Minute
	modelCachePeriod = time.Hour

	seatModelsLockWait = time.Minute
)

type seatModels struct {
	Folders []string `json:"folders"`
}

func (s *seatHost) modelCache(scratch string) *modelcache.Cache {
	cache := modelcache.New(filepath.Join(scratch, "serve-models"), s.actions.Config.ModelCacheBytes, s.logf)
	cache.Referenced = func() []string { return seatModelReferences(scratch) }
	return cache
}

func (s *seatHost) prepareModel(ctx context.Context, cache *modelcache.Cache, hf *modelserve.HuggingFace, source modelserve.ModelSource,
	access modelcache.Access, progress modelserve.Progress) (string, error) {
	download, cancel := context.WithTimeout(ctx, serveModelDownloadTimeout)
	defer cancel()
	prepared, err := cache.Prepare(download, hf, source, access, progress)
	if err != nil {
		return "", err
	}
	if err := s.holdModel(ctx, prepared, source); err != nil {
		prepared.Release()
		return "", err
	}

	if err := modelcache.Seal(prepared.Directory); err != nil {
		log.Printf("run seat %s: seal the model folder: %v", s.seat.SeatID, err)
	}
	return prepared.Directory, nil
}

func (s *seatHost) holdModel(ctx context.Context, prepared modelcache.Prepared, source modelserve.ModelSource) error {
	s.mu.Lock()
	locked := s.modelsUnlock != nil
	s.mu.Unlock()
	if !locked {

		wait, cancel := context.WithTimeout(ctx, seatModelsLockWait)
		unlock, err := serve.LockServeKey(wait, s.directory, seatModelsLock, true)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("run seat %s: its model lock is held elsewhere: going on without it", s.seat.SeatID)
			unlock = func() {}
		}
		s.mu.Lock()
		s.modelsUnlock = unlock
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.modelLeases = append(s.modelLeases, prepared.Release)
	if !slices.Contains(s.modelFolders, prepared.Directory) {
		s.modelFolders = append(s.modelFolders, prepared.Directory)
	}
	record := seatModels{Folders: slices.Clone(s.modelFolders)}
	s.mu.Unlock()
	if err := computehost.WriteAtomicJSON(filepath.Join(s.directory, seatModelsRecord), record); err != nil {
		return err
	}
	if prepared.Downloaded == 0 {
		s.logf("model %s@%s from the Worker's weight cache, nothing downloaded (%d files linked from blobs)",
			source.Repo, source.Revision, prepared.Linked)
		return nil
	}
	s.logf("model %s@%s: %d MiB downloaded, %d files linked from the Worker's weight cache",
		source.Repo, source.Revision, prepared.Downloaded>>20, prepared.Linked)
	return nil
}

func (s *seatHost) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if serve := s.seat.Serve; serve != nil && serve.Granted() {
		line = privateModelRedactor(*serve).Replace(line)
	}
	log.Printf("run seat %s: %s", s.seat.SeatID, line)
}

func privateModelRedactor(serve runseat.Serve) *strings.Replacer {
	name := runseat.PrivateModelName(serve.Model)
	var pairs []string
	for _, model := range []*runcontrol.ServedModel{&serve.Model, serve.Model.Base} {
		if model == nil || model.Repo == "" {
			continue
		}
		pairs = append(pairs, model.Repo+"@"+model.Revision, name, model.Repo, name,
			strings.ReplaceAll(model.Repo, "/", "--"), name)
		if model.Revision != "" {
			pairs = append(pairs, model.Revision, name)
		}
	}
	return strings.NewReplacer(pairs...)
}

func (s *seatHost) releaseModels(ended bool) {
	s.mu.Lock()
	leases, unlock := s.modelLeases, s.modelsUnlock
	s.modelLeases, s.modelFolders, s.modelsUnlock = nil, nil, nil
	s.mu.Unlock()
	if ended {
		removeSeatModels(s.directory)
	}
	for _, release := range leases {
		release()
	}
	if unlock != nil {
		unlock()
	}
}

func removeSeatModels(directory string) {
	if err := os.RemoveAll(filepath.Join(directory, "models")); err != nil {
		log.Printf("run seat: remove the model views of %s: %v", filepath.Base(directory), err)
	}
	_ = os.Remove(filepath.Join(directory, seatModelsRecord))
}

func seatDirectories(scratch string) []string {
	directories, _ := filepath.Glob(filepath.Join(scratch, "run-seats", "*"))
	return directories
}

func seatModelReferences(scratch string) []string {
	var folders []string
	for _, directory := range seatDirectories(scratch) {
		data, err := os.ReadFile(filepath.Join(directory, seatModelsRecord))
		if err != nil {
			continue
		}
		var record seatModels
		if json.Unmarshal(data, &record) == nil {
			folders = append(folders, record.Folders...)
		}
	}
	return folders
}

func sweepSeatModels(ctx context.Context, scratch string) {
	for _, directory := range seatDirectories(scratch) {
		_, recordErr := os.Lstat(filepath.Join(directory, seatModelsRecord))
		_, viewsErr := os.Lstat(filepath.Join(directory, "models"))
		if errors.Is(recordErr, os.ErrNotExist) && errors.Is(viewsErr, os.ErrNotExist) {
			continue
		}
		unlock, err := serve.LockServeKey(ctx, directory, seatModelsLock, false)
		if err != nil {
			continue
		}
		removeSeatModels(directory)
		unlock()
	}
}

func StartModelCache(ctx context.Context, config computehost.Config) {
	scratch, err := filepath.Abs(config.ScratchRoot)
	if err != nil {
		log.Printf("model cache: %v", err)
		return
	}
	cache := modelcache.New(filepath.Join(scratch, "serve-models"), config.ModelCacheBytes, log.Printf)
	cache.Referenced = func() []string { return seatModelReferences(scratch) }
	if config.ModelCacheBytes <= 0 {
		log.Printf("model cache: no budget (--serve-model-cache-bytes 0): models are never evicted and %s grows with every model the Worker serves", cache.Root())
	}
	go func() {
		wait := modelCacheGrace
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			sweepSeatModels(ctx, scratch)
			cache.Evict(ctx)
			wait = modelCachePeriod
		}
	}()
	hints, err := modelcache.ParseHints(config.ModelPrefetch)
	if err != nil {
		log.Printf("model cache: --serve-prefetch: %v", err)
		return
	}
	if len(hints) > 0 {
		log.Printf("model cache: prefetching %d models at most %d Mbit/s within %d MiB", len(hints),
			config.ModelPrefetchBytesPerSecond*8/1_000_000, config.ModelCacheBytes>>20)
		modelcache.StartPrefetch(ctx, cache, hints, config.ModelPrefetchBytesPerSecond)
	}
}
