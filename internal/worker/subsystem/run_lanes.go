package subsystem

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type runLanes struct {
	address string
	token   string
	client  *http.Client

	handoffs *http.Client
}

func newRunLanes(address, token string) (*runLanes, error) {
	transport, err := newCircuitTransport(address, token)
	if err != nil {
		return nil, err
	}
	return &runLanes{address: transport.address, token: token, client: &http.Client{Timeout: 30 * time.Second}, handoffs: &http.Client{}}, nil
}

func (l *runLanes) AttachLanes(ctx context.Context, attach runseat.LaneAttach) error {
	return l.call(ctx, l.client, "attach", attach, nil)
}

func (l *runLanes) ApplyLanes(ctx context.Context, streams runseat.LaneStreams) error {
	return l.call(ctx, l.handoffs, "streams", streams, nil)
}

func (l *runLanes) MountLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneMount, error) {
	var mounted runseat.LaneMount
	err := l.call(ctx, l.client, "mount", seat, &mounted)
	return mounted, err
}

func (l *runLanes) LaneState(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error) {
	var state runseat.LaneState
	err := l.call(ctx, l.client, "state", seat, &state)
	return state, err
}

func (l *runLanes) DetachLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error) {
	var state runseat.LaneState
	err := l.call(ctx, l.client, "detach", seat, &state)
	return state, err
}

func (l *runLanes) ExportState(ctx context.Context, handoff runseat.LaneHandoff) (string, error) {
	var exported runseat.LaneExported
	err := l.call(ctx, l.handoffs, "export", handoff, &exported)
	return exported.Path, err
}

func (l *runLanes) ImportState(ctx context.Context, handoff runseat.LaneHandoff) error {
	return l.call(ctx, l.handoffs, "import", handoff, nil)
}

func (l *runLanes) ExportAudit(ctx context.Context, audit runseat.LaneAudit) (runseat.LaneAuditExported, error) {
	var exported runseat.LaneAuditExported
	err := l.call(ctx, l.handoffs, "audit", audit, &exported)
	return exported, err
}

func (l *runLanes) call(ctx context.Context, client *http.Client, name string, body, into any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+l.address+"/v1/run-lanes/"+name, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+l.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		return fmt.Errorf("Worker lane host: HTTP %d: %s", response.StatusCode, failure.Error)
	}
	if into != nil {
		return json.Unmarshal(data, into)
	}
	return nil
}
