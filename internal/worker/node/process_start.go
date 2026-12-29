package node

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
)

var closedChannel = func() <-chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}()

func (p *Process) start(ctx context.Context, listener *planeapi.Listener, stderr *os.File) (*exec.Cmd, bool, error) {
	command, err := p.command(ctx, listener, stderr)
	if err != nil {
		return nil, false, err
	}
	if p.CgroupDir != "" {
		if release, ok := bornInCgroup(command, p.CgroupDir); ok {
			err = command.Start()
			release()
			if err == nil {
				return command, true, nil
			}

			p.cgroupFallback.Do(func() {
				log.Printf("plane %s: cannot start in its cgroup (%v); it moves there after it started", p.Name, err)
			})
			if command, err = p.command(ctx, listener, stderr); err != nil {
				return nil, false, err
			}
		}
	}
	if err := command.Start(); err != nil {
		return nil, false, fmt.Errorf("start the %s plane: %w", p.Name, err)
	}
	return command, false, nil
}
