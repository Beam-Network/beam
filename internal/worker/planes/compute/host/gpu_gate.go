package host

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const gpuCleanupRetry = 15 * time.Second

type GPUGate struct {
	mu     sync.Mutex
	reason error

	settled     chan struct{}
	settledOnce sync.Once
}

var closedChannel = func() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}()

func (g *GPUGate) Settled() <-chan struct{} {
	if g == nil {
		return closedChannel
	}
	return g.settled
}

func (g *GPUGate) settle() { g.settledOnce.Do(func() { close(g.settled) }) }

func (g *GPUGate) Refused() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reason == nil {
		return nil
	}
	return fmt.Errorf("GPU work refused until the GPU containers a previous run left are removed: %w", g.reason)
}

func (g *GPUGate) set(reason error) {
	g.mu.Lock()
	g.reason = reason
	g.mu.Unlock()
}

func StartGPUGate(ctx context.Context, ociBinary, lockDirectory string, declared int64, logf func(string, ...any)) *GPUGate {
	return startGPUGate(ctx, ociBinary, lockDirectory, declared, gpuCleanupRetry, logf)
}

func startGPUGate(ctx context.Context, ociBinary, lockDirectory string, declared int64, retry time.Duration, logf func(string, ...any)) *GPUGate {
	gate := &GPUGate{reason: errors.New("the removal is under way"), settled: make(chan struct{})}
	go func() {
		defer gate.settle()
		logged := ""
		for {
			err := removeLeftoverGPUContainers(ociBinary, lockDirectory, declared)
			if err == nil {
				gate.set(nil)
				gate.settle()
				if logged != "" {
					logf("GPU work accepted: the GPU containers a previous run left are removed")
				}
				return
			}
			gate.set(err)
			gate.settle()
			if err.Error() != logged {
				logf("%v; CPU and transfer work go on, the removal is retried every %s", gate.Refused(), retry)
				logged = err.Error()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
		}
	}()
	return gate
}
