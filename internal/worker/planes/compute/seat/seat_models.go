package seat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (s *seatHost) fetchModels(ctx context.Context) *seatFailure {
	s.models = map[string]map[string]string{}
	need := int64(0)
	seen := map[string]bool{}
	for _, slot := range s.seat.Slots {
		if len(slot.Models) == 0 {
			continue
		}
		if slot.Sandbox.Runtime != computehost.SandboxOCI {
			return failf("model_unavailable", false, "slot %s: this Worker mounts bound models into OCI slots only, not %s", slot.Slot, slot.Sandbox.Runtime)
		}
		for _, name := range sortedModelNames(slot.Models) {
			model := slot.Models[name]
			if model.Confidential {
				return failf("model_unavailable", false, "slot %s: model %s is an organization model, which never reaches a Worker", slot.Slot, name)
			}
			for _, file := range model.Files {
				key := model.Source + "\n" + model.Endpoint + "\n" + model.Repo + "\n" + model.Revision + "\n" + file.Path
				if !seen[key] {
					seen[key] = true
					need += file.SizeBytes
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}

	if scratch := s.spec.Resources.ScratchBytes; scratch > 0 && need > scratch {
		return failf("model_unavailable", false, "the bound models take %d MiB, more than the seat's %d MiB of scratch", need>>20, scratch>>20)
	}
	scratch, err := filepath.Abs(s.actions.Config.ScratchRoot)
	if err != nil {
		return failf("sandbox_failed", false, "%v", err)
	}
	grant := ""
	if s.readsWithRunGrant() {
		var failure *seatFailure
		if grant, failure = s.runGrant(ctx); failure != nil {
			return failure
		}
	}
	cache := s.modelCache(scratch)
	downloader := modelserve.NewHuggingFace(cache.Root())
	downloader.HubOrigins = modelserve.HubOriginsFrom(strings.Join(s.seat.ModelHubOrigins, ","))
	if s.modelClient != nil {
		downloader.Client = s.modelClient
	}
	views := filepath.Join(s.directory, "models")

	if err := os.RemoveAll(views); err != nil {
		return failf("sandbox_failed", true, "clear the model folders: %v", err)
	}
	for _, slot := range s.seat.Slots {
		if len(slot.Models) == 0 {
			continue
		}
		s.models[slot.Slot] = map[string]string{}
		for _, name := range sortedModelNames(slot.Models) {
			model := slot.Models[name]
			source := boundModelSource(model)

			access := modelcache.Access{}
			if model.ReadsWithRunGrant() {
				access.HubKey = grant
			}
			directory, err := s.prepareModel(ctx, cache, downloader, source, access, nil)
			if err != nil {
				return modelFailure(slot.Slot, name, err)
			}
			view := filepath.Join(views, slot.Slot, name)
			if err := linkModelView(directory, view, source.Files); err != nil {
				return failf("model_unavailable", true, "slot %s: model %s: %v", slot.Slot, name, err)
			}
			s.models[slot.Slot][name] = view
		}
	}
	go cache.Evict(context.WithoutCancel(ctx))
	if os.Getuid() == 0 {

		if err := chownFolders(views, computehost.SandboxNobodyID, computehost.SandboxNobodyID); err != nil {
			return failf("sandbox_failed", true, "hand the model folders to the sandbox user: %v", err)
		}
	}
	return nil
}

func modelFailure(slot, name string, err error) *seatFailure {
	var coded *modelserve.Error
	if errors.As(err, &coded) {
		return failf("model_unavailable", coded.Retryable, "slot %s: model %s: %s", slot, name, coded.Message)
	}
	return failf("model_unavailable", true, "slot %s: model %s: %v", slot, name, err)
}

func linkModelView(directory, view string, files []modelserve.ModelFile) error {
	if err := os.MkdirAll(view, 0o755); err != nil {
		return err
	}
	for _, file := range files {
		target := filepath.Join(view, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.Link(filepath.Join(directory, filepath.FromSlash(file.Path)), target); err != nil {
			return fmt.Errorf("lay out %s: %w", file.Path, err)
		}
	}
	return nil
}

func chownFolders(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(path string, item os.DirEntry, err error) error {
		if err != nil || !item.IsDir() {
			return err
		}
		return os.Lchown(path, uid, gid)
	})
}

func boundModelSource(model runcontrol.BoundModel) modelserve.ModelSource {
	files := make([]modelserve.ModelFile, 0, len(model.Files))
	for _, file := range model.Files {
		files = append(files, modelserve.ModelFile{Path: file.Path, Size: file.SizeBytes, SHA256: file.SHA256})
	}
	return modelserve.ModelSource{Source: model.Source, Endpoint: model.Endpoint, Format: model.Format, Entry: model.Entry,
		Repo: model.Repo, Revision: model.Revision, Files: files}
}

func sortedModelNames(models map[string]runcontrol.BoundModel) []string {
	names := make([]string, 0, len(models))
	for name := range models {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *seatHost) modelMounts(slot runseat.SlotAction) map[string]string {
	return s.models[slot.Slot]
}
