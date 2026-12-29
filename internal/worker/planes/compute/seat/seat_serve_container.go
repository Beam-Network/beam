package seat

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/storagehttp"
)

func servedModelSource(model runcontrol.ServedModel) modelserve.ModelSource {
	files := make([]modelserve.ModelFile, 0, len(model.Files))
	for _, file := range model.Files {
		files = append(files, modelserve.ModelFile{Path: file.Path, Size: file.SizeBytes, SHA256: file.SHA256})
	}
	source := modelserve.ModelSource{Source: model.Source, Endpoint: model.Endpoint, Format: model.Format, Entry: model.Entry,
		Repo: model.Repo, Revision: model.Revision, Files: files}
	if model.Base != nil {
		base := servedModelSource(*model.Base)
		source.Base = &base
	}
	return source
}

func (s *seatServe) managerOptions(scratch, engine string) modelserve.Options {
	host := s.host
	return modelserve.Options{
		StateDirectory:        filepath.Join(host.directory, "serve"),
		ModelDirectory:        filepath.Join(scratch, "serve-models"),
		Data:                  s.store,
		HTTPClient:            &http.Client{Timeout: serveModelDownloadTimeout},
		Logf:                  host.logf,
		AgentID:               computehost.LabelSafe(host.seat.AttemptID),
		Engine:                engine,
		FetchProgram:          s.fetchProgram,
		EnsureImage:           computehost.ServeImagePolicy(s.serve.ImagePullRegistries, host.actions.Config.RegistryAuth),
		ContainerGPU:          serveContainerGPU(host.gpuDevices, host.gpuLocks),
		ContainerUser:         serveContainerUser(os.Geteuid() == 0),
		ContainerScratchLimit: host.scratchLimit(),
		FileClient:            storagehttp.NewClient(0),
	}
}

func serveContainerUser(root bool) *modelserve.ContainerUser {
	if !root {
		return nil
	}
	return &modelserve.ContainerUser{UID: computehost.SandboxNobodyID, GID: computehost.SandboxNobodyID}
}

func serveContainerGPU(devices []string, lockDirectory string) *modelserve.ContainerGPU {
	if len(devices) == 0 {
		return &modelserve.ContainerGPU{Kind: "none", Why: "the seat reserved no GPU"}
	}
	joined := strings.Join(devices, ",")
	return &modelserve.ContainerGPU{Kind: "nvidia", Why: "the seat's locked GPUs " + joined, Args: []string{
		`--gpus="device=` + joined + `"`,
		computehost.GPUDriverCapabilitiesArg,
		"--label=" + computehost.GPUOwnerLabel + "=" + computehost.GPUOwner(lockDirectory),
		"--label=" + computehost.GPUContainerLabel + "=" + joined,
	}}
}

func ociEngineBinary(configured string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	for _, name := range []string{"docker", "podman"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("Docker or Podman is required for serve seats")
}

func (s *seatServe) prepareModels(ctx context.Context, cache *modelcache.Cache, hf *modelserve.HuggingFace, model modelserve.ModelSource) *seatFailure {
	sources := []modelserve.ModelSource{model}
	if model.Base != nil {
		sources = append(sources, *model.Base)
	}
	for _, source := range sources {
		if _, err := s.host.prepareModel(ctx, cache, hf, source, modelcache.Access{}, nil); err != nil {
			return failf("artifact_unavailable", true, "model %s@%s: %v", source.Repo, source.Revision, err)
		}
	}
	return nil
}
