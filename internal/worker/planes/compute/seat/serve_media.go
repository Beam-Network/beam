package seat

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

const serveMediaProtocol = "serve-media/v1"

const serveMediaStreamWait = time.Minute

func (s *seatServe) mediaStreamWait() time.Duration {
	if s.mediaWait > 0 {
		return s.mediaWait
	}
	return serveMediaStreamWait
}

var serveMediaAttachmentID = regexp.MustCompile(`^mmed_[a-z0-9]{8,40}$`)

type serveMediaSlot struct {
	id string

	claimed bool

	arrived chan struct{}
	room    *modelserve.LinkMediaRoom
}

func (s *seatServe) stoppedLocked() chan struct{} {
	if s.stopped == nil {
		s.stopped = make(chan struct{})
	}
	return s.stopped
}

func (s *seatServe) claimMedia(payload json.RawMessage) (*serveMediaSlot, *modelserve.Error) {
	request, err := modelserve.ParseMediaAttachRequest(payload)
	if err != nil {
		coded := &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: err.Error()}
		if typed, ok := err.(*modelserve.Error); ok {
			coded = typed
		}
		return nil, coded
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, &modelserve.Error{Code: modelserve.CodeRuntimeUnavailable, Message: "the seat is stopping"}
	}
	slot := s.media
	switch {
	case slot == nil:
		slot = &serveMediaSlot{id: request.AttachmentID, arrived: make(chan struct{})}
		s.media = slot
	case slot.id != request.AttachmentID:
		return nil, &modelserve.Error{Code: modelserve.CodeBusy, Message: "this seat already runs the live view " + slot.id + " (one per seat)"}
	case slot.claimed:
		return nil, &modelserve.Error{Code: modelserve.CodeBusy, Message: "the live view " + slot.id + " is already attached"}
	}
	slot.claimed = true
	return slot, nil
}

func (s *seatServe) awaitMedia(ctx context.Context, slot *serveMediaSlot) (*modelserve.LinkMediaRoom, *modelserve.Error) {
	s.mu.Lock()
	stopped := s.stoppedLocked()
	s.mu.Unlock()
	wait := s.mediaStreamWait()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-slot.arrived:
		return slot.room, nil
	case <-timer.C:
		return nil, &modelserve.Error{Code: modelserve.CodeMediaUnavailable, Retryable: true,
			Message: fmt.Sprintf("the relay opened no serve-media/v1 stream for %s within %s", slot.id, wait)}
	case <-ctx.Done():
		return nil, &modelserve.Error{Code: modelserve.CodeMediaUnavailable, Retryable: true, Message: "the attach request ended before its stream opened"}
	case <-stopped:
		return nil, &modelserve.Error{Code: modelserve.CodeRuntimeUnavailable, Message: "the seat is stopping"}
	}
}

func (s *seatServe) releaseMedia(slot *serveMediaSlot) {
	s.mu.Lock()
	if s.media == slot {
		s.media = nil
	}
	room := slot.room
	s.mu.Unlock()
	if room != nil {
		room.Close()
	}
}

func (s *seatServe) endMediaStream() {
	s.mu.Lock()
	slot := s.media
	s.media = nil
	var room *modelserve.LinkMediaRoom
	if slot != nil {
		room = slot.room
	}
	s.mu.Unlock()
	if room != nil {
		room.Link().End(modelserve.MediaLinkSessionStopped, "")
		room.Close()
	}
}

func (s *seatServe) mediaStream(response http.ResponseWriter, request *http.Request, attachmentID string) {
	if !serveMediaAttachmentID.MatchString(attachmentID) {
		serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeNotFound, "no such attachment")
		return
	}
	if !lanes.HeaderHasToken(request.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(request.Header.Get("Upgrade")), modelserve.MediaLinkUpgrade) {
		response.Header().Set("Connection", "Upgrade")
		response.Header().Set("Upgrade", modelserve.MediaLinkUpgrade)
		serve.WriteServeError(response, http.StatusUpgradeRequired, modelserve.CodeInputInvalid,
			"a serve-media/v1 stream is an HTTP/1.1 upgrade to "+modelserve.MediaLinkUpgrade)
		return
	}
	s.mu.Lock()
	slot := s.media
	switch {
	case s.closing:
		s.mu.Unlock()
		serve.WriteServeError(response, http.StatusServiceUnavailable, modelserve.CodeRuntimeUnavailable, "the seat is stopping")
		return
	case slot == nil:
		slot = &serveMediaSlot{id: attachmentID, arrived: make(chan struct{})}
		s.media = slot
	case slot.id != attachmentID:
		s.mu.Unlock()
		serve.WriteServeError(response, http.StatusConflict, modelserve.CodeBusy, "this seat already runs the live view "+slot.id+" (one per seat)")
		return
	case slot.room != nil:
		s.mu.Unlock()
		serve.WriteServeError(response, http.StatusConflict, modelserve.CodeBusy, "the live view "+slot.id+" already has its stream")
		return
	}
	s.mu.Unlock()
	conn, buffered, err := http.NewResponseController(response).Hijack()
	if err != nil {
		s.dropUnclaimedMedia(slot)
		serve.WriteServeError(response, http.StatusInternalServerError, modelserve.CodeRuntimeUnavailable, "the stream cannot be taken over")
		return
	}

	_ = conn.SetDeadline(time.Time{})
	_, err = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + modelserve.MediaLinkUpgrade + "\r\n\r\n")
	if err == nil {
		err = buffered.Flush()
	}
	if err != nil {
		_ = conn.Close()
		s.dropUnclaimedMedia(slot)
		return
	}

	room := modelserve.NewLinkMediaRoom(&lanes.UpgradedConn{Conn: conn, Reader: buffered.Reader})
	s.mu.Lock()
	if s.media != slot || s.closing {
		closing := s.closing
		s.mu.Unlock()
		reason, message := modelserve.MediaLinkError, "the attach of "+attachmentID+" ended before its stream opened"
		if closing {
			reason, message = modelserve.MediaLinkSessionStopped, ""
		}
		room.Link().End(reason, message)
		room.Close()
		return
	}
	slot.room = room
	close(slot.arrived)
	s.mu.Unlock()
	go s.watchMediaStream(slot, room)
}

func (s *seatServe) watchMediaStream(slot *serveMediaSlot, room *modelserve.LinkMediaRoom) {
	wait := s.mediaStreamWait()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-room.Link().Done():
	case <-timer.C:
	}
	s.mu.Lock()
	orphan := !slot.claimed && s.media == slot
	if orphan {
		s.media = nil
	}
	s.mu.Unlock()
	if orphan {
		log.Printf("run seat %s: the serve-media/v1 stream %s ended unclaimed", s.host.seat.SeatID, slot.id)
		room.Link().End(modelserve.MediaLinkError, "no serve.media.attach claimed this stream within "+wait.String())
		room.Close()
	}
}

func (s *seatServe) dropUnclaimedMedia(slot *serveMediaSlot) {
	s.mu.Lock()
	if s.media == slot && !slot.claimed {
		s.media = nil
	}
	s.mu.Unlock()
}
