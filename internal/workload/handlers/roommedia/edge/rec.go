package edge

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

func (r *Role) serveRecord(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		broadcast.WriteError(response, http.StatusBadRequest, "invalid_request", "GET only")
		return
	}
	now := time.Now()
	access, status, code := r.records.Authorize(r.node, request, now)
	if status != 0 {
		broadcast.WriteError(response, status, code, "")
		return
	}
	rest := strings.TrimPrefix(request.URL.Path, "/v1/"+broadcast.RouteRecord+"/"+r.node.SessionID+"/")
	object, ok := broadcast.ParseRecordObject(rest)
	if !ok {
		broadcast.WriteError(response, http.StatusNotFound, "not_found", "")
		return
	}
	written := 0
	answer := r.players.Record(access, object.Class(), object.Media(), r.players.Now())
	defer func() { answer.Done(written) }()
	ttl := broadcast.RecordRewrittenTTL
	if object.Immutable() {
		ttl = 0
	}
	key := broadcast.RouteRecord + ":" + r.node.SessionID + "/" + object.Path()
	status, body, err := r.fetchHeld(response, request, access, broadcast.RouteRecord, key, object.Path(), "", ttl, now)
	if errors.Is(err, errRateLimited) {
		broadcast.WriteRateLimited(response)
		return
	}
	if err != nil {
		code, statusCode := "upstream_unavailable", http.StatusBadGateway
		if errors.Is(err, errExpired) {
			code, statusCode = "topology_expired", http.StatusServiceUnavailable
		}
		broadcast.WriteError(response, statusCode, code, "")
		return
	}
	if status != http.StatusOK {
		response.Header().Set("Content-Type", "application/json")
		response.Header().Set("Cache-Control", "no-store")
		response.WriteHeader(status)
		_, _ = response.Write(body)
		return
	}
	connection := r.viewers.Connection(r.env.Usage, request, access)
	written = broadcast.ServeBytes(response, request, body, object.ContentType(), object.CacheControl())
	connection.Add(written)
	r.env.EgressB.Add(int64(written))
}
