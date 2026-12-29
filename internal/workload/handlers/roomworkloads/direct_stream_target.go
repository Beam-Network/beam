package roomworkloads

import (
	"encoding/binary"
	"net/http"
	"strconv"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func (s *streamSession) serveTarget(response http.ResponseWriter, request *http.Request, role streamRole, action string) {
	switch action {
	case "frames":
		if requireMethod(response, request, http.MethodGet) {
			defer s.track(role)()
			s.targetFrames(response, request, role.member)
		}
	case "ack":
		if requireMethod(response, request, http.MethodPost) {
			defer s.track(role)()
			s.targetAck(response, request, role.member)
		}
	case "close":
		if requireMethod(response, request, http.MethodPost) {
			defer s.track(role)()
			s.targetClose(response, request, role.member)
		}
	default:
		writeStreamError(response, http.StatusNotFound, "not_found", "unknown stream endpoint", nil)
	}
}

func (s *streamSession) targetFrames(response http.ResponseWriter, request *http.Request, member string) {
	query := request.URL.Query()
	after, hasAfter, afterErr := queryUint(query, "after")
	maxBytes, hasMaxBytes, maxErr := queryUint(query, "max_bytes")
	wait, waitErr := queryWait(query)
	if afterErr != nil || !hasAfter || maxErr != nil || (hasMaxBytes && maxBytes == 0) || waitErr != nil {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "after is required; max_bytes and wait_ms must be valid", nil)
		return
	}
	limit := uint64(streamDefaultBatchBytes)
	if hasMaxBytes {
		limit = min(maxBytes, streamMaxBatchBytes)
	}
	s.mu.Lock()
	target := s.targets[member]
	deadline := s.handler.now().Add(wait)
	first := true
	for {
		if closed, reply := s.targetClosedLocked(target); closed {
			s.mu.Unlock()
			reply(response)
			return
		}
		if s.baseKnown && after < s.base-1 {
			base := s.base
			s.mu.Unlock()
			writeStreamError(response, http.StatusConflict, "before_base",
				"this attempt starts after the requested sequence", &streamErrorExtra{baseSequence: &base})
			return
		}
		if first {
			first = false
			s.activateLocked(target)
			s.advanceTargetLocked(target, after)
			continue
		}
		if s.baseKnown && s.state != streamEnded {
			if start := max(after, s.committed) + 1; start <= s.accepted {
				body := s.batchLocked(target, start, limit)
				headers := s.frameHeadersLocked()
				s.mu.Unlock()
				headers.write(response.Header())
				response.Header().Set("Content-Type", streamFramesContentType)
				response.Header().Set("Content-Length", strconv.Itoa(len(body)))
				response.WriteHeader(http.StatusOK)
				_, _ = response.Write(body)
				return
			}
		}
		if target.state == contracts.RoomStreamTargetCompleted || (s.finalKnown && after >= s.final) ||
			!s.handler.now().Before(deadline) {
			headers := s.frameHeadersLocked()
			s.mu.Unlock()
			headers.write(response.Header())
			response.WriteHeader(http.StatusNoContent)
			return
		}
		if !s.wait(request.Context(), deadline) {
			s.mu.Unlock()
			return
		}
	}
}

func (s *streamSession) batchLocked(target *streamTarget, start, limit uint64) []byte {
	var body []byte
	for seq := start; seq <= s.accepted; seq++ {
		frame := s.frames[seq]
		if len(body) > 0 && uint64(len(body)+streamRecordHeaderBytes+len(frame)) > limit {
			break
		}
		body = binary.BigEndian.AppendUint64(body, seq)
		body = binary.BigEndian.AppendUint32(body, uint32(len(frame)))
		body = append(body, frame...)
		target.served = max(target.served, seq)
	}
	return body
}

type streamFrameHeaders struct {
	base, accepted uint64
	final          *uint64
}

func (s *streamSession) frameHeadersLocked() streamFrameHeaders {
	headers := streamFrameHeaders{accepted: s.accepted, final: s.finalLocked()}
	if s.baseKnown {
		headers.base = s.base
	}
	return headers
}

func (h streamFrameHeaders) write(header http.Header) {
	header.Set("X-Beam-Stream-Base-Sequence", strconv.FormatUint(h.base, 10))
	header.Set("X-Beam-Stream-Accepted-Through", strconv.FormatUint(h.accepted, 10))
	if h.final != nil {
		header.Set("X-Beam-Stream-Final-Sequence", strconv.FormatUint(*h.final, 10))
	}
}

func (s *streamSession) targetClosedLocked(target *streamTarget) (bool, func(http.ResponseWriter)) {
	if target.state == contracts.RoomStreamTargetDropped || target.state == contracts.RoomStreamTargetFailed {
		state, reason := target.state, target.reason
		return true, func(response http.ResponseWriter) {
			writeStreamError(response, http.StatusGone, "target_closed", "this target is "+state, &streamErrorExtra{reason: reason})
		}
	}
	if s.state == streamEnded && liveTarget(target.state) {
		return true, func(response http.ResponseWriter) {
			writeStreamError(response, http.StatusGone, "session_ended", "the stream lease has ended", nil)
		}
	}
	return false, nil
}

func (s *streamSession) targetAck(response http.ResponseWriter, request *http.Request, member string) {
	var body struct {
		DeliveredThrough *uint64 `json:"delivered_through"`
	}
	if !decodeStreamBody(request, &body) || body.DeliveredThrough == nil {
		writeStreamError(response, http.StatusBadRequest, "invalid_request", "ack requires delivered_through", nil)
		return
	}
	delivered := *body.DeliveredThrough
	s.mu.Lock()
	target := s.targets[member]
	if closed, reply := s.targetClosedLocked(target); closed {
		s.mu.Unlock()
		reply(response)
		return
	}
	if delivered < target.delivered || delivered > max(target.served, target.delivered) {
		s.mu.Unlock()
		writeStreamError(response, http.StatusBadRequest, "ack_beyond_served",
			"delivered_through must not decrease or pass the highest served sequence", nil)
		return
	}
	s.activateLocked(target)
	s.advanceTargetLocked(target, delivered)
	reply := struct {
		DeliveredThrough uint64  `json:"delivered_through"`
		CommittedThrough uint64  `json:"committed_through"`
		FinalSequence    *uint64 `json:"final_sequence"`
		State            string  `json:"state"`
	}{target.delivered, s.committed, s.finalLocked(), target.state}
	s.mu.Unlock()
	writeStreamJSON(response, http.StatusOK, reply)
}

func (s *streamSession) targetClose(response http.ResponseWriter, request *http.Request, member string) {
	var body struct {
		State            string  `json:"state"`
		DeliveredThrough *uint64 `json:"delivered_through"`
		Reason           string  `json:"reason"`
	}
	if !decodeStreamBody(request, &body) || body.DeliveredThrough == nil ||
		(body.State != contracts.RoomStreamTargetDropped && body.State != contracts.RoomStreamTargetFailed) ||
		body.Reason == "" || len(body.Reason) > 512 {
		writeStreamError(response, http.StatusBadRequest, "invalid_request",
			"close requires state dropped or failed, delivered_through, and a reason of at most 512 bytes", nil)
		return
	}
	s.mu.Lock()
	target := s.targets[member]
	if !liveTarget(target.state) {
		s.mu.Unlock()
		response.WriteHeader(http.StatusNoContent)
		return
	}
	if closed, reply := s.targetClosedLocked(target); closed {
		s.mu.Unlock()
		reply(response)
		return
	}
	if *body.DeliveredThrough > max(target.served, target.delivered) {
		s.mu.Unlock()
		writeStreamError(response, http.StatusBadRequest, "ack_beyond_served", "delivered_through passes the highest served sequence", nil)
		return
	}
	target.delivered = max(target.delivered, *body.DeliveredThrough)
	reason := body.Reason
	s.setTargetLocked(target, body.State, &reason)
	s.settleLocked()
	s.mu.Unlock()
	response.WriteHeader(http.StatusNoContent)
}
