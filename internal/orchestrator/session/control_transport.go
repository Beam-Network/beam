package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/vmihailenco/msgpack/v5"
)

func (control *Control) runHeartbeat(ctx context.Context, failures chan<- error) {
	ticker := time.NewTicker(controlHeartbeatInterval)
	defer ticker.Stop()
	consecutiveFailures := 0
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-control.families.changed():
			if err = control.publishCapability(ctx, false); err != nil && transientControlError(ctx, err) {

				log.Printf("BeamCore capability_update after a family change failed: %v", err)
				continue
			}
		case <-ticker.C:
			err = control.Request(ctx, "heartbeat", map[string]any{})
			if err == nil {
				err = control.publishCapability(ctx, false)
			}
		}
		if err == nil {
			consecutiveFailures = 0
			continue
		}
		if !transientControlError(ctx, err) {
			reportHeartbeatFailure(ctx, failures, err)
			return
		}
		consecutiveFailures++
		log.Printf("BeamCore heartbeat failed (%d/%d consecutive): %v", consecutiveFailures, controlHeartbeatFailureLimit, err)
		if consecutiveFailures >= controlHeartbeatFailureLimit {
			reportHeartbeatFailure(ctx, failures, err)
			return
		}
	}
}

func reportHeartbeatFailure(ctx context.Context, failures chan<- error, err error) {
	select {
	case failures <- err:
	case <-ctx.Done():
	}
}

func TransientControlError(ctx context.Context, err error) bool {
	return transientControlError(ctx, err)
}

func transientControlError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	return errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)
}

func retryTransientControl(ctx context.Context, operation string, attempt func() error) error {
	backoff := controlRetryInitialBackoff
	for {
		err := attempt()
		if err == nil || !transientControlError(ctx, err) {
			return err
		}
		log.Printf("%s failed, retrying in %s: %v", operation, backoff, err)
		wait := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return ctx.Err()
		case <-wait.C:
		}
		backoff = min(2*backoff, controlRetryMaxBackoff)
	}
}

func DecodePayload(encoded []byte, messageType string) ([]byte, error) {
	var payload map[string]any
	if err := msgpack.Unmarshal(encoded, &payload); err != nil {
		return nil, err
	}
	if payload["type"] != messageType {
		return nil, fmt.Errorf("BeamCore %s payload has type %v", messageType, payload["type"])
	}
	return json.Marshal(payload)
}

func (control *Control) Request(ctx context.Context, messageType string, payload any) error {
	_, err := control.RequestReply(ctx, messageType, payload)
	return err
}

type ReplyError struct {
	MessageType string

	Reply     any
	ReplyType string

	Reason string
}

func (e *ReplyError) Error() string {
	return fmt.Sprintf("BeamCore rejected %s with %v: %s", e.MessageType, e.Reply, fallback(e.Reason, "no reason supplied"))
}

func (control *Control) RequestReply(ctx context.Context, messageType string, payload any) (json.RawMessage, error) {
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var normalizedPayload map[string]any
	if err := json.Unmarshal(jsonPayload, &normalizedPayload); err != nil {
		return nil, err
	}
	if normalizedPayload == nil {
		normalizedPayload = map[string]any{}
	}
	normalizedPayload["type"] = messageType
	encoded, err := msgpack.Marshal(normalizedPayload)
	if err != nil {
		return nil, err
	}
	requestContext, cancel := context.WithTimeout(ctx, control.config.RequestTimeout)
	defer cancel()
	message, err := control.conn.RequestWithContext(requestContext, control.subject("orch", messageType), encoded)
	if err != nil {
		return nil, err
	}
	var response map[string]any
	if err := msgpack.Unmarshal(message.Data, &response); err != nil {
		return nil, err
	}
	if replyType, _ := response["type"].(string); replyType != controlReplyType(messageType) {
		reason, _ := response["reason"].(string)
		if reason == "" {
			reason, _ = response["message"].(string)
		}
		return nil, &ReplyError{MessageType: messageType, Reply: response["type"], ReplyType: replyType, Reason: reason}
	}
	encodedPayload, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	if messageType == "capability_update" {
		var acknowledgement struct {
			Accepted bool   `json:"accepted"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal(encodedPayload, &acknowledgement); err != nil {
			return nil, err
		}
		if !acknowledgement.Accepted {
			return nil, fmt.Errorf("BeamCore rejected capability_update: %s", fallback(acknowledgement.Reason, "not accepted"))
		}
	}
	return encodedPayload, nil
}

func (control *Control) Publish(messageType string, payload map[string]any) error {
	encoded, err := msgpack.Marshal(payload)
	if err != nil {
		return err
	}
	return control.conn.Publish(control.subject("orch", messageType), encoded)
}

func controlReplyType(messageType string) string {
	if messageType == "set_ready" {
		return "ready_state"
	}
	return messageType + "_ack"
}

func (control *Control) subject(direction, messageType string) string {
	return fmt.Sprintf("%s.%s.%s.%s.%s", strings.Trim(control.config.ControlPrefix, "."), control.config.Environment,
		direction, strings.ToLower(control.config.Hotkey), messageType)
}
