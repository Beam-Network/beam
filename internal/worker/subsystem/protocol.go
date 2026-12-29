package subsystem

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const maxIPCBytes = planeapi.MaxFrameBytes

type Request = planeapi.Request

type Event = planeapi.Event

type emitter struct {
	mu      sync.Mutex
	encoder *json.Encoder
}

func (e *emitter) send(event Event) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.encoder.Encode(event)
}

func ServeOne(ctx context.Context, handler runtime.Handler, input io.Reader, output io.Writer) error {
	if handler == nil {
		return errors.New("subsystem handler is required")
	}
	decoder := json.NewDecoder(io.LimitReader(input, maxIPCBytes))
	decoder.DisallowUnknownFields()
	var request Request
	if err := decoder.Decode(&request); err != nil {
		return fmt.Errorf("decode subsystem request: %w", err)
	}
	stream := &emitter{encoder: json.NewEncoder(output)}
	return planeapi.Execute(ctx, handler, request, stream.send)
}

func decodeEvents(input io.Reader, consume func(Event) error) error {
	scanner := bufio.NewScanner(io.LimitReader(input, maxIPCBytes))
	scanner.Buffer(make([]byte, 64<<10), maxIPCBytes)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return fmt.Errorf("decode subsystem event: %w", err)
		}
		if err := consume(event); err != nil {
			return err
		}
	}
	return scanner.Err()
}
