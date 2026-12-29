//go:build !unix

package host

import "github.com/Beam-Network/beam/internal/worker/gpulock"

const GPUSupported = false

func prepareGPULockDirectory(directory string) error { return gpulock.Prepare(directory) }

func AcquireGPUs(directory string, count, declared int64) ([]string, func(), error) {
	return gpulock.Exclusive(directory, count, declared)
}
