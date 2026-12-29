package modelserve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

type callEvent struct {
	chunk     *ChunkFrame
	result    *CallResultFrame
	progress  *ProgressFrame
	jobResult *JobResultFrame
	err       *Error
}

type inFlight struct {
	events chan callEvent
	done   chan struct{}
}

type session struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	logf    func(string, ...any)
	name    string

	mu      sync.Mutex
	ready   chan []string
	failure *Error

	requests map[string]*inFlight
	done     chan struct{}
	stderr   *boundedBuffer
	waitErr  error

	watch *processWatch

	media map[string]chan any
}

func (s *session) setWatch(watch *processWatch) {
	s.mu.Lock()
	s.watch = watch
	s.mu.Unlock()
}

func startSession(cmd *exec.Cmd, name string, logf func(string, ...any)) (*session, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &boundedBuffer{limit: 64 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, failf(CodeProgramFailed, true, "start %s: %v", name, err)
	}
	s := &session{cmd: cmd, stdin: stdin, logf: logf, name: name, ready: make(chan []string, 1), done: make(chan struct{}), stderr: stderr}
	go s.read(stdout)
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.waitErr = err
		if s.failure == nil {
			message := "the program exited"
			if err != nil {
				message = fmt.Sprintf("the program exited: %v", err)
			}
			if tail := s.stderr.Tail(600); tail != "" {
				message += ": " + tail
			}
			s.failure = failf(CodeProgramFailed, true, "%s", message)
		}
		failure := s.failure
		requests := s.inFlightNow()
		s.mu.Unlock()
		for _, request := range requests {
			select {
			case request.events <- callEvent{err: failure}:
			default:
			}
		}
		close(s.done)
	}()
	return s, nil
}

func (s *session) read(stdout io.Reader) {
	reader := bufio.NewReaderSize(stdout, MaxProgramLineBytes+1)
	for {
		line, err := readLine(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.fail(failf(CodeProgramFailed, false, "protocol error: %v", err))
			}
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		frame, err := ParseProgramFrame(line)
		if err != nil {
			s.fail(failf(CodeProgramFailed, false, "protocol error: %v", err))
			return
		}
		s.handle(frame)
	}
}

func readLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, fmt.Errorf("a line exceeds %d bytes", MaxProgramLineBytes)
	}
	if err != nil && len(line) == 0 {
		return nil, err
	}
	return append([]byte(nil), line...), nil
}

func (s *session) handle(frame any) {
	switch typed := frame.(type) {
	case *ReadyFrame:
		select {
		case s.ready <- typed.Operations:
		default:
		}
	case *LogFrame:
		if s.logf != nil {
			s.logf("model service %s [%s]: %s", s.name, typed.Level, typed.Message)
		}
	case *FailedFrame:
		s.fail(failf(CodeProgramFailed, false, "%s: %s", typed.Code, truncate(typed.Message, 2000)))
	case *ChunkFrame:
		s.deliver(typed.RequestID, callEvent{chunk: typed})
	case *CallResultFrame:
		s.deliver(typed.RequestID, callEvent{result: typed})
	case *ProgressFrame:
		s.deliver(typed.JobID, callEvent{progress: typed})
	case *JobResultFrame:
		s.deliver(typed.JobID, callEvent{jobResult: typed})
	case *ErrorFrame:
		if typed.AttachmentID != "" {
			s.deliverMedia(typed.AttachmentID, typed)
			return
		}
		target := typed.RequestID
		if target == "" {
			target = typed.JobID
		}
		if target == "" {
			return
		}
		s.deliver(target, callEvent{err: programCallError(typed)})
	case *MediaOpenedFrame:
		s.deliverMedia(typed.AttachmentID, typed)
	case *MediaOutFrame:
		s.deliverMedia(typed.AttachmentID, typed)
	case *MediaKeyframeFrame:
		s.deliverMedia(typed.AttachmentID, typed)
	case *MediaStatsFrame:
		s.deliverMedia(typed.AttachmentID, typed)
	case *MediaClosedFrame:
		s.deliverMedia(typed.AttachmentID, typed)
	default:
		s.fail(failf(CodeProgramFailed, false, "protocol error: a program does not send %T", frame))
	}
}

func (s *session) deliver(requestID string, event callEvent) {
	s.mu.Lock()
	request := s.requests[requestID]
	s.mu.Unlock()
	if request == nil {
		return
	}
	select {
	case request.events <- event:
	case <-request.done:
	case <-s.done:
	}
}

func (s *session) inFlightNow() []*inFlight {
	requests := make([]*inFlight, 0, len(s.requests))
	for _, request := range s.requests {
		requests = append(requests, request)
	}
	return requests
}

func (s *session) begin(id string) (*inFlight, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return nil, nil, s.failure
	}
	if _, taken := s.requests[id]; taken {
		return nil, nil, failf(CodeInputInvalid, false, "request %s is already running", id)
	}
	if s.requests == nil {
		s.requests = map[string]*inFlight{}
	}
	request := &inFlight{events: make(chan callEvent, 64), done: make(chan struct{})}
	s.requests[id] = request
	return request, func() {
		s.mu.Lock()
		delete(s.requests, id)
		s.mu.Unlock()
		close(request.done)
	}, nil
}

func (s *session) openMedia(attachmentID string) chan any {
	events := make(chan any, 64)
	s.mu.Lock()
	if s.media == nil {
		s.media = map[string]chan any{}
	}
	s.media[attachmentID] = events
	s.mu.Unlock()
	return events
}

func (s *session) closeMedia(attachmentID string) {
	s.mu.Lock()
	delete(s.media, attachmentID)
	s.mu.Unlock()
}

func (s *session) deliverMedia(attachmentID string, frame any) {
	s.mu.Lock()
	events := s.media[attachmentID]
	s.mu.Unlock()
	if events == nil {
		return
	}
	select {
	case events <- frame:
		return
	default:
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case events <- frame:
	case <-timer.C:
	case <-s.done:
	}
}

func (s *session) fail(err *Error) {
	s.mu.Lock()
	if s.failure == nil {
		s.failure = err
	}
	requests := s.inFlightNow()
	s.mu.Unlock()
	for _, request := range requests {
		select {
		case request.events <- callEvent{err: err}:
		default:
		}
	}
	s.kill()
}

func (s *session) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *session) failureNow() *Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

func (s *session) send(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data)+1 > MaxProgramLineBytes {
		return failf(CodeInputInvalid, false, "the request exceeds the program's %d-byte line limit", MaxProgramLineBytes)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	done := make(chan error, 1)
	go func() { _, err := s.stdin.Write(append(data, '\n')); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			return failf(CodeProgramFailed, true, "the program stopped reading: %v", err)
		}
		return nil
	case <-time.After(10 * time.Second):
		return failf(CodeProgramFailed, true, "the program stopped reading its input")
	}
}

func (s *session) load(ctx context.Context, model LoadModel, options map[string]json.RawMessage, concurrency *int, timeout time.Duration) ([]string, error) {
	if err := s.send(LoadFrame{Type: FrameLoad, Protocol: ProgramProtocol, Model: model, Options: options, Concurrency: concurrency}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case operations := <-s.ready:
		return operations, nil
	case <-s.done:
		return nil, s.failureNow()
	case <-timer.C:
		return nil, failf(CodeProgramFailed, true, "the program did not load the model within %s", timeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const cancelGrace = 10 * time.Second

func (s *session) call(ctx context.Context, id, operation string, input map[string]json.RawMessage, timeout, hold time.Duration, cancel <-chan struct{}, chunk func(*ChunkFrame) error) (result *CallResultFrame, settled <-chan struct{}, err error) {
	request, end, err := s.begin(id)
	if err != nil {
		return nil, settledNow, err
	}

	abandoned := false
	defer func() {
		if abandoned {
			settled = s.drain(request, end, hold)
			return
		}
		end()
		settled = settledNow
	}()
	events := request.events
	if input == nil {
		input = map[string]json.RawMessage{}
	}
	if err := s.send(CallFrame{Type: FrameCall, RequestID: id, Operation: operation, Input: input}); err != nil {
		return nil, nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var grace <-chan time.Time
	for {
		select {
		case <-cancel:
			cancel = nil
			_ = s.send(CancelFrame{Type: FrameCancel, RequestID: id})
			grace = time.After(cancelGrace)
		case <-grace:
			abandoned = true
			return nil, nil, failf(CodeProgramFailed, false, "the request was cancelled")
		case event := <-events:
			switch {
			case event.err != nil:
				return nil, nil, event.err
			case event.result != nil:
				return event.result, nil, nil
			default:
				if err := chunk(event.chunk); err != nil {
					_ = s.send(CancelFrame{Type: FrameCancel, RequestID: id})
					abandoned = true
					return nil, nil, err
				}
			}
		case <-s.done:
			return nil, nil, s.failureNow()
		case <-timer.C:
			_ = s.send(CancelFrame{Type: FrameCancel, RequestID: id})
			abandoned = true
			return nil, nil, failf(CodeProgramFailed, true, "the call took longer than %s", timeout)
		case <-ctx.Done():
			_ = s.send(CancelFrame{Type: FrameCancel, RequestID: id})
			abandoned = true
			return nil, nil, ctx.Err()
		}
	}
}

var settledNow = func() <-chan struct{} {
	closed := make(chan struct{})
	close(closed)
	return closed
}()

func (s *session) drain(request *inFlight, end func(), hold time.Duration) <-chan struct{} {
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		defer end()
		timer := time.NewTimer(hold)
		defer timer.Stop()
		for {
			select {
			case event := <-request.events:
				if event.err != nil || event.result != nil {
					return
				}
			case <-s.done:
				return
			case <-timer.C:
				return
			}
		}
	}()
	return settled
}

var errJobUnanswered = failf(CodeProgramFailed, false, "the program did not stop the job within %s of its cancel", cancelGrace)

func (s *session) job(ctx context.Context, frame JobFrame, timeout time.Duration, cancel <-chan struct{}, progress func(*ProgressFrame)) (*JobResultFrame, error) {
	request, end, err := s.begin(frame.JobID)
	if err != nil {
		return nil, err
	}
	defer end()
	events := request.events
	frame.Type = FrameJob
	if err := s.send(frame); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	done := ctx.Done()
	var grace <-chan time.Time
	var stopped error
	stop := func(reason error) {
		if stopped != nil {
			return
		}
		stopped = reason
		_ = s.send(CancelFrame{Type: FrameCancel, JobID: frame.JobID})
		grace = time.After(cancelGrace)
	}
	for {
		select {
		case <-cancel:
			cancel = nil
			stop(failf(CodeProgramFailed, false, "the job was cancelled"))
		case <-timer.C:
			stop(failf(CodeProgramFailed, false, "the job took longer than %s", timeout))
		case <-done:
			done = nil
			stop(ctx.Err())
		case <-grace:
			return nil, errJobUnanswered
		case event := <-events:
			switch {
			case stopped != nil && (event.err != nil || event.jobResult != nil):
				return nil, stopped
			case event.err != nil:
				return nil, event.err
			case event.jobResult != nil:
				return event.jobResult, nil
			case event.progress != nil && stopped == nil:
				progress(event.progress)
			}
		case <-s.done:
			return nil, s.failureNow()
		}
	}
}

func (s *session) shutdown(grace time.Duration) {
	s.mu.Lock()
	watch := s.watch
	s.mu.Unlock()
	if watch != nil {
		select {
		case <-s.done:
		default:
			_, _ = watch.sample()
		}
	}
	_ = s.send(ShutdownFrame{Type: FrameShutdown})
	_ = s.stdin.Close()
	select {
	case <-s.done:
	case <-time.After(grace):
		s.kill()
		<-s.done
	}
}

func (s *session) kill() {
	s.mu.Lock()
	watch := s.watch
	s.mu.Unlock()
	if watch != nil {
		watch.killAll()
	}
	select {
	case <-s.done:

		return
	default:
	}
	if s.cmd.Process != nil {
		killProcessGroup(s.cmd.Process.Pid)
		_ = s.cmd.Process.Kill()
	}
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.limit {
		b.data = append([]byte(nil), b.data[len(b.data)-b.limit:]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) Tail(n int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	data := b.data
	if len(data) > n {
		data = data[len(data)-n:]
	}
	return string(bytes.TrimSpace(data))
}

func programCallError(frame *ErrorFrame) *Error {
	code, retryable := CodeProgramFailed, false
	switch frame.Code {
	case "input_invalid":
		code = CodeInputInvalid
	case CodeChainUnavailable:
		code, retryable = CodeChainUnavailable, true
	case CodeChainFailed:
		code = CodeChainFailed
	}
	return failf(code, retryable, "%s: %s", frame.Code, truncate(frame.Message, 2000))
}
