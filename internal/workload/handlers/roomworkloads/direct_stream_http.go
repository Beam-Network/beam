package roomworkloads

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *streamSession) authenticate(request *http.Request) (streamRole, bool) {
	authorization := request.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "Bearer ") {
		return streamRole{}, false
	}
	provided := []byte(strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")))
	var role streamRole
	found := false
	if subtle.ConstantTimeCompare(provided, []byte(s.sourceToken)) == 1 {
		role, found = streamRole{source: true}, true
	}
	for _, target := range s.targetTokens {
		if subtle.ConstantTimeCompare(provided, []byte(target.AccessToken)) == 1 {
			role, found = streamRole{member: target.TargetMemberID}, true
		}
	}
	return role, found
}

func (s *streamSession) attemptMatches(request *http.Request) bool {
	epoch, epochErr := strconv.ParseUint(strings.TrimSpace(request.Header.Get("X-Beam-Stream-Epoch")), 10, 64)
	attempt, attemptErr := strconv.ParseUint(strings.TrimSpace(request.Header.Get("X-Beam-Stream-Attempt")), 10, 64)
	return epochErr == nil && attemptErr == nil && epoch == s.epoch && attempt == s.attempt
}

func (s *streamSession) track(role streamRole) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	peer := &s.source
	if role.source {
		s.sourceActive = true
	} else {
		target := s.targets[role.member]
		target.joined = true
		peer = &target.peer
	}
	peer.inFlight++
	peer.lastSeen = s.handler.now()
	return func() {
		s.mu.Lock()
		peer.inFlight--
		peer.lastSeen = s.handler.now()
		s.mu.Unlock()
	}
}

func serveStream(session *streamSession, response http.ResponseWriter, request *http.Request, parts []string) {
	if session == nil {
		writeStreamError(response, http.StatusNotFound, "session_not_found", "no stream session at this path", nil)
		return
	}
	role, ok := session.authenticate(request)
	if !ok {
		writeStreamError(response, http.StatusUnauthorized, "unauthorized", "missing or unknown access token", nil)
		return
	}
	if !session.attemptMatches(request) {
		writeStreamError(response, http.StatusConflict, "attempt_mismatch",
			"X-Beam-Stream-Epoch and X-Beam-Stream-Attempt must name this attempt", nil)
		return
	}
	switch {
	case len(parts) == 1 && parts[0] == "heartbeat":
		if requireMethod(response, request, http.MethodPost) {
			defer session.track(role)()
			session.heartbeat(response, role)
		}
	case len(parts) >= 1 && parts[0] == "source":
		if !role.source {
			writeStreamError(response, http.StatusForbidden, "forbidden", "a target token cannot use source endpoints", nil)
			return
		}
		session.serveSource(response, request, parts[1:])
	case len(parts) == 3 && parts[0] == "targets":
		if _, exists := session.targets[parts[1]]; !exists {
			writeStreamError(response, http.StatusNotFound, "target_not_found", "no such stream target", nil)
			return
		}
		if role.source || role.member != parts[1] {
			writeStreamError(response, http.StatusForbidden, "forbidden", "this token cannot act for that target", nil)
			return
		}
		session.serveTarget(response, request, role, parts[2])
	default:
		writeStreamError(response, http.StatusNotFound, "not_found", "unknown stream endpoint", nil)
	}
}

func (s *streamSession) heartbeat(response http.ResponseWriter, role streamRole) {
	s.mu.Lock()
	if role.source {
		receipt := s.receiptLocked()
		ended := s.state == streamEnded
		s.mu.Unlock()
		if ended {
			writeStreamError(response, http.StatusGone, "session_ended", "the stream lease has ended", &streamErrorExtra{receipt: receipt})
			return
		}
		writeStreamJSON(response, http.StatusOK, receipt)
		return
	}
	target := s.targets[role.member]
	if s.state == streamEnded && liveTarget(target.state) {
		s.mu.Unlock()
		writeStreamError(response, http.StatusGone, "session_ended", "the stream lease has ended", nil)
		return
	}
	reply := struct {
		State         string  `json:"state"`
		FinalSequence *uint64 `json:"final_sequence"`
	}{target.state, s.finalLocked()}
	s.mu.Unlock()
	writeStreamJSON(response, http.StatusOK, reply)
}

type streamErrorExtra struct {
	receipt      *streamReceipt
	baseSequence *uint64
	reason       *string
}

func writeStreamError(response http.ResponseWriter, status int, code, detail string, extra *streamErrorExtra) {
	if len(detail) > streamDetailLimit {
		detail = detail[:streamDetailLimit]
	}
	body := struct {
		Error        string         `json:"error"`
		Detail       string         `json:"detail"`
		Receipt      *streamReceipt `json:"receipt,omitempty"`
		BaseSequence *uint64        `json:"base_sequence,omitempty"`
		Reason       *string        `json:"reason,omitempty"`
	}{Error: code, Detail: detail}
	if extra != nil {
		body.Receipt, body.BaseSequence, body.Reason = extra.receipt, extra.baseSequence, extra.reason
	}
	writeStreamJSON(response, status, body)
}

func writeStreamJSON(response http.ResponseWriter, status int, value any) {
	encoded, _ := json.Marshal(value)
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	response.WriteHeader(status)
	_, _ = response.Write(encoded)
}

func requireMethod(response http.ResponseWriter, request *http.Request, method string) bool {
	if request.Method == method {
		return true
	}
	response.Header().Set("Allow", method)
	writeStreamError(response, http.StatusMethodNotAllowed, "method_not_allowed", "use "+method, nil)
	return false
}

func decodeStreamBody(request *http.Request, value any) bool {
	decoder := json.NewDecoder(io.LimitReader(request.Body, streamRequestBodyLimit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil {
		return false
	}
	return !decoder.More()
}

func queryUint(query url.Values, name string) (uint64, bool, error) {
	raw, present := query[name]
	if !present {
		return 0, false, nil
	}
	if len(raw) != 1 {
		return 0, true, errors.New("repeated query parameter")
	}
	value, err := strconv.ParseUint(raw[0], 10, 64)
	return value, true, err
}

func queryWait(query url.Values) (time.Duration, error) {
	value, present, err := queryUint(query, "wait_ms")
	if err != nil {
		return 0, err
	}
	if !present {
		return streamDefaultWait, nil
	}
	return time.Duration(min(value, uint64(streamMaxWait/time.Millisecond))) * time.Millisecond, nil
}
