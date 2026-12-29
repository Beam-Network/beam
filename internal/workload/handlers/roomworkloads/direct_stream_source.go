package roomworkloads

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (s *streamSession) serveSource(response http.ResponseWriter, request *http.Request, parts []string) {
	role := streamRole{source: true}
	switch {
	case len(parts) == 2 && parts[0] == "frames":
		if requireMethod(response, request, http.MethodPost) {
			defer s.track(role)()
			s.postFrame(response, request, parts[1])
		}
	case len(parts) == 1 && parts[0] == "receipt":
		if requireMethod(response, request, http.MethodGet) {
			defer s.track(role)()
			s.sourceReceipt(response, request)
		}
	case len(parts) == 1 && parts[0] == "end":
		if requireMethod(response, request, http.MethodPost) {
			defer s.track(role)()
			s.sourceEnd(response, request)
		}
	default:
		writeStreamError(response, http.StatusNotFound, "not_found", "unknown stream endpoint", nil)
	}
}

func (s *streamSession) postFrame(response http.ResponseWriter, request *http.Request, rawSequence string) {
	seq, err := strconv.ParseUint(rawSequence, 10, 64)
	if err != nil || seq == 0 {
		response.Header().Set("Connection", "close")
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "frame sequence must be a positive integer", nil)
		return
	}
	base, ok := declaredBase(request)
	if !ok {
		response.Header().Set("Connection", "close")
		writeStreamError(response, http.StatusBadRequest, "invalid_request", streamBaseHeader+" must be a positive integer", nil)
		return
	}
	switch {
	case request.ContentLength < 0:
		response.Header().Set("Connection", "close")
		writeStreamError(response, http.StatusLengthRequired, "length_required", "frames require Content-Length", nil)
		return
	case request.ContentLength == 0:
		writeStreamError(response, http.StatusBadRequest, "empty_frame", "frames carry 1 to 65536 bytes", nil)
		return
	case request.ContentLength > contracts.RoomStreamMaxFrameBytes:
		response.Header().Set("Connection", "close")
		writeStreamError(response, http.StatusRequestEntityTooLarge, "frame_too_large", "frames carry at most 65536 bytes", nil)
		return
	}
	data := make([]byte, request.ContentLength)
	if _, err := io.ReadFull(request.Body, data); err != nil {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "frame body is shorter than Content-Length", nil)
		return
	}
	if seq == 1 && !bytes.HasPrefix(data, []byte("BMS1")) {
		writeStreamError(response, http.StatusBadRequest, "invalid_protected_stream", "a stream starts with a BMS1 header", nil)
		return
	}
	s.acceptFrame(response, request.Context(), base, seq, data)
}

func declaredBase(request *http.Request) (uint64, bool) {
	base, err := strconv.ParseUint(strings.TrimSpace(request.Header.Get(streamBaseHeader)), 10, 64)
	return base, err == nil && base > 0
}

func (s *streamSession) acceptFrame(response http.ResponseWriter, ctx context.Context, base, seq uint64, data []byte) {
	s.mu.Lock()
	now := s.handler.now()
	fail := func(status int, code, detail string) {
		receipt := s.receiptLocked()
		s.mu.Unlock()
		writeStreamError(response, status, code, detail, &streamErrorExtra{receipt: receipt})
	}
	if s.state == streamEnded {
		fail(http.StatusGone, "session_ended", "the stream lease has ended")
		return
	}
	if !s.declareBaseLocked(base, now) {
		fail(http.StatusConflict, "base_mismatch", "this attempt already has another base sequence")
		return
	}
	if seq < s.base {
		fail(http.StatusConflict, "sequence_gap", "frame precedes this attempt's base sequence")
		return
	}
	if seq <= s.accepted {
		if seq <= s.committed || bytes.Equal(s.frames[seq], data) {
			receipt := s.receiptLocked()
			s.mu.Unlock()
			writeStreamJSON(response, http.StatusOK, receipt)
			return
		}
		fail(http.StatusConflict, "frame_conflict", "frame differs from the accepted frame")
		return
	}
	if s.state == streamEnding {
		fail(http.StatusConflict, "frame_conflict", "frame follows the declared final sequence")
		return
	}
	if seq > s.accepted+streamPipelineDepth {
		fail(http.StatusConflict, "sequence_gap", "frame is too far ahead of accepted_through")
		return
	}
	if held, ok := s.held[seq]; ok {
		if !bytes.Equal(held.data, data) {
			fail(http.StatusConflict, "frame_conflict", "frame differs from the pending frame")
			return
		}
		held.waiters++
	} else {
		if s.buffered+s.heldBytes+int64(len(data)) > s.maxBuffer {
			fail(http.StatusTooManyRequests, "window_full", "frame exceeds max_buffer_bytes beyond the commit")
			return
		}
		s.held[seq] = &heldFrame{data: data, waiters: 1}
		s.heldBytes += int64(len(data))
	}
	s.advanceLocked()
	deadline := now.Add(s.handler.holdTimeout)
	for {
		switch {
		case seq <= s.accepted:
			receipt := s.receiptLocked()
			s.mu.Unlock()
			writeStreamJSON(response, http.StatusOK, receipt)
			return
		case s.state == streamEnded:
			fail(http.StatusGone, "session_ended", "the stream lease has ended")
			return
		case !now.Before(deadline):
			s.releaseHeldLocked(seq)
			fail(http.StatusConflict, "sequence_gap", "missing predecessors did not arrive in time")
			return
		}
		if !s.wait(ctx, deadline) {
			s.releaseHeldLocked(seq)
			s.mu.Unlock()
			return
		}
		now = s.handler.now()
	}
}

func (s *streamSession) wait(ctx context.Context, until time.Time) bool {
	changed := s.notify
	s.mu.Unlock()
	timer := time.NewTimer(max(0, until.Sub(s.handler.now())))
	select {
	case <-changed:
	case <-timer.C:
	case <-ctx.Done():
	}
	timer.Stop()
	s.mu.Lock()
	return ctx.Err() == nil
}

func (s *streamSession) sourceReceipt(response http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	after, hasAfter, err := queryUint(query, "committed_after")
	wait, waitErr := queryWait(query)
	if err != nil || waitErr != nil {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "committed_after and wait_ms must be non-negative integers", nil)
		return
	}
	s.mu.Lock()
	if s.state == streamEnded {
		receipt := s.receiptLocked()
		s.mu.Unlock()
		writeStreamError(response, http.StatusGone, "session_ended", "the stream lease has ended", &streamErrorExtra{receipt: receipt})
		return
	}
	version := s.version
	deadline := s.handler.now().Add(wait)
	for hasAfter && s.committed <= after && s.version == version && s.handler.now().Before(deadline) {
		if !s.wait(request.Context(), deadline) {
			s.mu.Unlock()
			return
		}
	}
	receipt := s.receiptLocked()
	s.mu.Unlock()
	writeStreamJSON(response, http.StatusOK, receipt)
}

func (s *streamSession) sourceEnd(response http.ResponseWriter, request *http.Request) {
	var body struct {
		FinalSequence *uint64 `json:"final_sequence"`
		Reason        string  `json:"reason"`
	}
	if !decodeStreamBody(request, &body) || (body.Reason != "eof" && body.Reason != "renewed" && body.Reason != "aborted") ||
		(body.Reason != "aborted" && body.FinalSequence == nil) {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "end requires reason eof, renewed or aborted and a final_sequence", nil)
		return
	}
	base, ok := declaredBase(request)
	if !ok {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", streamBaseHeader+" must be a positive integer", nil)
		return
	}
	s.mu.Lock()
	fail := func(status int, code, detail string) {
		receipt := s.receiptLocked()
		s.mu.Unlock()
		writeStreamError(response, status, code, detail, &streamErrorExtra{receipt: receipt})
	}
	if s.state == streamEnded {
		fail(http.StatusGone, "session_ended", "the stream lease has ended")
		return
	}
	if !s.declareBaseLocked(base, s.handler.now()) {
		fail(http.StatusConflict, "base_mismatch", "this attempt already has another base sequence")
		return
	}
	if body.Reason == "aborted" {
		s.failOpenTargetsLocked(contracts.RoomStreamReasonSourceAborted)
		s.endLocked(contracts.RoomStreamSourceAborted)
		receipt := s.receiptLocked()
		s.mu.Unlock()
		writeStreamJSON(response, http.StatusOK, receipt)
		return
	}

	final := *body.FinalSequence
	if final != s.accepted {
		fail(http.StatusConflict, "frames_missing", "final_sequence must equal accepted_through")
		return
	}
	if s.state == streamOpen {
		s.state, s.finalKnown, s.final = streamEnding, true, final
		s.changeLocked()
		for _, member := range s.members {
			if target := s.targets[member]; liveTarget(target.state) && target.delivered >= final {
				s.setTargetLocked(target, contracts.RoomStreamTargetCompleted, nil)
			}
		}
		s.settleLocked()
	}
	receipt := s.receiptLocked()
	s.mu.Unlock()
	writeStreamJSON(response, http.StatusOK, receipt)
}
