package host

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

const leftoverRemoveTimeout = 2 * time.Minute

type workloadContainerRemover interface {
	RemoveWorkloadContainers(ctx context.Context, workloadID, attemptID string) error
}

func (h *Handler) RemoveWorkloadContainers(ctx context.Context, workloadID, attemptID string) error {
	remover, ok := h.Runner.(workloadContainerRemover)
	if !ok || workloadLabels(workloadID, attemptID) == nil {
		return nil
	}
	return remover.RemoveWorkloadContainers(ctx, workloadID, attemptID)
}

func (r *strongSandboxRunner) RemoveWorkloadContainers(ctx context.Context, workloadID, attemptID string) error {
	binary, err := r.ociRuntimeBinary()
	if err != nil {
		return err
	}
	return removeWorkloadContainers(ctx, binary, workloadID, attemptID)
}

func removeWorkloadContainers(ctx context.Context, binary, workloadID, attemptID string) error {
	ctx, cancel := context.WithTimeout(ctx, leftoverRemoveTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, binary, "ps", "-aq",
		"--filter", "label="+domain.ContainerWorkloadLabel+"="+workloadID,
		"--filter", "label="+domain.ContainerAttemptLabel+"="+attemptID).Output()
	if err != nil {
		return fmt.Errorf("list the containers of %s/%s: %w", workloadID, attemptID, withStderr(err))
	}
	ids := strings.Fields(string(output))
	if len(ids) == 0 {
		return nil
	}
	return forceRemove(ctx, binary, ids...)
}
