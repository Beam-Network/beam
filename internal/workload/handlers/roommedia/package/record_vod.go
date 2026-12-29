package packager

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

type recordVOD struct {
	env         *broadcast.Env
	node        *broadcast.Node
	generations int64
	auth        broadcast.RecordAuth
	viewers     broadcast.Viewers
	players     *broadcast.Players
	cache       objectCache
}

func runRecordVOD(ctx context.Context, env *broadcast.Env) error {
	recording := env.Node.Spec.Details.Recording
	if recording == nil || recording.Generations == nil {
		return errors.New("a vod package node needs its recording and generation count")
	}
	if env.Bucket == nil {
		return fmt.Errorf("recording bucket: %w", env.BucketErr)
	}
	role := &recordVOD{env: env, node: env.Node, generations: *recording.Generations,
		cache:   objectCache{limit: max(env.Config.CacheMemoryBytes/4, 256<<20), entries: map[string][]byte{}},
		players: broadcast.NewPlayers(env.Usage.Reporter(), env.Node, env.StateDir)}
	defer role.players.Start(ctx)()
	remove := env.Router.Handle(&broadcast.Route{Kind: broadcast.RouteRecord, SessionID: role.node.SessionID, Node: role.node,
		Handler: http.HandlerFunc(role.serve)})
	defer remove()

	announce := func() {
		env.Announce([]mc.TopologyEndpoint{{Kind: "hls", URL: env.URL("/v1/hls/" + role.node.SessionID)}})
	}
	announce()
	env.Players = role.viewers.Players
	go env.RunLoad(ctx, 2*time.Second, announce)
	for {
		changed := role.node.Changed()
		if _, present := role.node.Self(); !present {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

func (v *recordVOD) serve(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		broadcast.WriteError(response, http.StatusBadRequest, "invalid_request", "GET only")
		return
	}

	broadcast.Hold(response, time.Minute)
	access, status, code := v.auth.Authorize(v.node, request, time.Now())
	if status != 0 {
		broadcast.WriteError(response, status, code, "")
		return
	}
	rest := strings.TrimPrefix(request.URL.Path, "/v1/"+broadcast.RouteRecord+"/"+v.node.SessionID+"/")
	object, ok := broadcast.ParseRecordObject(rest)
	if !ok || object.Generation > v.generations {
		broadcast.WriteError(response, http.StatusNotFound, "not_found", "")
		return
	}
	written := 0
	answer := v.players.Record(access, object.Class(), object.Media(), v.players.Now())
	defer func() { answer.Done(written) }()
	body, err := v.get(request.Context(), object.Path())
	if errors.Is(err, broadcast.ErrObjectNotFound) {
		broadcast.WriteError(response, http.StatusNotFound, "not_found", "")
		return
	}
	if err != nil {
		broadcast.WriteError(response, http.StatusServiceUnavailable, "not_found", "bucket unavailable")
		return
	}
	connection := v.viewers.Connection(v.env.Usage, request, access)
	written = broadcast.ServeBytes(response, request, body, object.ContentType(), object.CacheControl())
	connection.Add(written)
	v.env.EgressB.Add(int64(written))
}

func (v *recordVOD) get(ctx context.Context, path string) ([]byte, error) {
	if body, ok := v.cache.get(path); ok {
		return body, nil
	}
	body, err := v.env.Bucket.Get(ctx, v.node.Spec.Details.RecordingPrefix(true)+path)
	if err != nil {
		return nil, err
	}
	v.cache.put(path, body)
	return body, nil
}
