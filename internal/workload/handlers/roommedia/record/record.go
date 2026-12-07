package record

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

func Validate(topology *mc.Topology) error {
	if topology.Protection.Mode != "e2ee" {
		return errors.New("a record node records e2ee sessions only (spec 9.14)")
	}
	return nil
}

func Run(ctx context.Context, env *broadcast.Env) error {
	recording := env.Node.Spec.Details.Recording
	if recording == nil {
		return errors.New("a record node needs its recording")
	}
	if err := Validate(env.Node.Topology()); err != nil {
		return err
	}
	w := newWriter(env, *recording)
	if err := w.open(ctx, env); err != nil {
		return err
	}
	if !w.start() {
		return fmt.Errorf("recording bucket: %w", env.BucketErr)
	}
	defer w.finish()
	env.Announce(nil)
	go env.RunLoad(ctx, 2*time.Second, nil)
	node := env.Node
	backoff := time.Second
	for ctx.Err() == nil {
		if _, present := node.Self(); !present {
			return nil
		}
		parent, ok := node.Parent()
		whep := broadcast.Endpoint(parent, "whep")
		if !ok || parent.Role != mc.RoleSFU || whep == "" {
			node.NoteParentWait("whep")
			select {
			case <-ctx.Done():
				return nil
			case <-node.Changed():
			case <-time.After(10 * time.Second):
			}
			continue
		}
		started := time.Now()
		runCtx, cancel := watchParent(ctx, node, parent)
		err := newUpstream(env, w, parent).run(runCtx, whep)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("media record %s: sfu %s: %v", node.NodeID, parent.NodeID, err)
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 15*time.Second)
	}
	return nil
}

func watchParent(ctx context.Context, node *broadcast.Node, parent mc.TopologyNode) (context.Context, context.CancelFunc) {
	runCtx, cancel := context.WithCancel(ctx)
	whep := broadcast.Endpoint(parent, "whep")
	go func() {
		for {
			select {
			case <-runCtx.Done():
				return
			case <-node.Changed():
				_, present := node.Self()
				current, ok := node.Parent()
				if !present || !ok || current.NodeID != parent.NodeID || broadcast.Endpoint(current, "whep") != whep {
					cancel()
					return
				}
			}
		}
	}()
	return runCtx, cancel
}
