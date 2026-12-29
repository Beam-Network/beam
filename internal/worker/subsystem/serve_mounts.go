package subsystem

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type serveMounts struct {
	address string
	token   string
	client  *http.Client
}

func newServeMounts(address, token string) (*serveMounts, error) {
	transport, err := newCircuitTransport(address, token)
	if err != nil {
		return nil, err
	}
	return &serveMounts{address: transport.address, token: token, client: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (m *serveMounts) MountServe(ctx context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error) {
	body, err := json.Marshal(mount)
	if err != nil {
		return runseat.ServeMountReply{}, err
	}
	var reply runseat.ServeMountReply
	if err := m.call(ctx, http.MethodPost, "/v1/serve-mounts", body, &reply); err != nil {
		return runseat.ServeMountReply{}, err
	}
	return reply, nil
}

func (m *serveMounts) UnmountServe(ctx context.Context, seatID, attemptID string) error {
	return m.call(ctx, http.MethodDelete, "/v1/serve-mounts/"+url.PathEscape(seatID)+"?attempt_id="+url.QueryEscape(attemptID), nil, nil)
}

func (m *serveMounts) call(ctx context.Context, method, path string, body []byte, into any) error {
	request, err := http.NewRequestWithContext(ctx, method, "http://"+m.address+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+m.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := m.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		return fmt.Errorf("Worker serve mount: HTTP %d: %s", response.StatusCode, failure.Error)
	}
	if into != nil {
		return json.Unmarshal(data, into)
	}
	return nil
}
