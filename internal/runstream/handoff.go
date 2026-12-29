package runstream

import (
	"context"
	"errors"
	"fmt"
)

var ErrSeatDetached = errors.New("runstream: the seat detached")

type handoff struct {
	kind    string
	message any
	done    chan struct{}

	path    string
	verdict string
	err     error
}

func (l *Lanes) RequestExport(ctx context.Context, seatID, requestID, forSeat string) (string, error) {
	request, err := l.handoff(seatID, requestID, &SocketExportRequest{Type: SocketExportRequestType, RequestID: requestID, ForSeat: forSeat})
	if err != nil {
		return "", err
	}
	select {
	case <-request.done:
		return request.path, request.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (l *Lanes) RequestImport(ctx context.Context, seatID, requestID, path string) error {
	if !ValidWorkspacePath(path) {
		return fmt.Errorf("runstream: %q is not a workspace path", path)
	}
	request, err := l.handoff(seatID, requestID, &SocketImportRequest{Type: SocketImportRequestType, RequestID: requestID, Path: path})
	if err != nil {
		return err
	}
	select {
	case <-request.done:
		return request.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Lanes) RequestAudit(ctx context.Context, seatID string, request SocketAuditRequest) (string, string, error) {
	if !ValidWorkspacePath(request.Path) {
		return "", "", fmt.Errorf("runstream: %q is not a workspace path", request.Path)
	}
	request.Type = SocketAuditRequestType
	pending, err := l.handoff(seatID, request.Audit, &request)
	if err != nil {
		return "", "", err
	}
	select {
	case <-pending.done:
		return pending.verdict, pending.path, pending.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

func (l *Lanes) handoff(seatID, requestID string, message any) (*handoff, error) {
	kind := SocketExportRequestType
	switch message.(type) {
	case *SocketImportRequest:
		kind = SocketImportRequestType
	case *SocketAuditRequest:
		kind = SocketAuditRequestType
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	seat := l.local[seatID]
	if seat == nil || seat.stopped {
		return nil, fmt.Errorf("%w: %s", ErrNotLocalSeat, seatID)
	}
	if request := seat.handoffs[requestID]; request != nil {
		if request.kind != kind {
			return nil, fmt.Errorf("runstream: request %s of seat %s is an %s", requestID, seatID, request.kind)
		}
		return request, nil
	}
	request := &handoff{kind: kind, message: message, done: make(chan struct{})}
	if seat.handoffs == nil {
		seat.handoffs = map[string]*handoff{}
	}
	seat.handoffs[requestID] = request
	seat.handoffOrder = append(seat.handoffOrder, requestID)
	seat.sendLocked(message, nil, -1)
	return request, nil
}

func (s *localSeat) resendHandoffsLocked() {
	for _, id := range s.handoffOrder {
		if request := s.handoffs[id]; !request.answered() {
			s.sendLocked(request.message, nil, -1)
		}
	}
}

func (s *localSeat) answerLocked(requestID, kind, path, verdict string) error {
	request := s.handoffs[requestID]
	if request == nil || request.kind != kind || request.answered() {
		return breach("%s answers no pending %s %s", kindAnswer(kind), kind, requestID)
	}
	request.path, request.verdict = path, verdict
	close(request.done)
	return nil
}

func (s *localSeat) endHandoffsLocked() {
	for _, request := range s.handoffs {
		if !request.answered() {
			request.err = ErrSeatDetached
			close(request.done)
		}
	}
}

func (r *handoff) answered() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func kindAnswer(kind string) string {
	switch kind {
	case SocketExportRequestType:
		return SocketExportDoneType
	case SocketAuditRequestType:
		return SocketAuditDoneType
	}
	return SocketImportDoneType
}
