package actionrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	BadSubject               = "bad_subject"
	TypeMismatch             = "type_mismatch"
	UnknownField             = "unknown_field"
	MissingField             = "missing_field"
	InvalidValue             = "invalid_value"
	SecretsNotSupported      = "secrets_not_supported"
	MemberLossPolicyReserved = "member_loss_policy_reserved"
)

type Issue struct {
	Code    string
	Path    string
	Message string
}

type ValidationError struct {
	Issues []Issue
}

func (err *ValidationError) Error() string {
	parts := make([]string, 0, len(err.Issues))
	for _, issue := range err.Issues {
		parts = append(parts, fmt.Sprintf("%s at %q: %s", issue.Code, issue.Path, issue.Message))
	}
	return "action-run/v1 payload refused: " + strings.Join(parts, "; ")
}

func refused(code, path, message string) error {
	return &ValidationError{Issues: []Issue{{Code: code, Path: path, Message: message}}}
}

const (
	ClientSubjectPrefix       = "beam.action.client.v1"
	OrchestratorSubjectPrefix = "beam.orch.action.v1"
)

var (
	clientSubjectTypes = map[string]bool{"launch": true, "cancel": true, "status": true, "events": true}
	clientReplyTypes   = map[string]bool{"launch_ack": true, "cancel_ack": true, "status_reply": true}
	orchestratorTypes  = map[string]bool{
		"action_capability": true, "action_provisioned": true, "action_offer_rejected": true,
		"action_heartbeat": true, "action_progress": true, "action_result": true,
		"action_reconcile_report": true, "action_start_ack": true, "action_membership_ack": true,
		"action_cancel_ack": true, "action_checkpoint_ack": true,
	}
	runtimeTypes = map[string]bool{
		"action_offer": true, "action_start": true, "action_membership": true, "action_cancel": true,
		"action_reconcile": true, "action_checkpoint": true, "action_capability_ack": true,
		"action_provisioned_ack": true, "action_offer_rejected_ack": true, "action_heartbeat_ack": true,
		"action_progress_ack": true, "action_result_ack": true, "action_reconcile_report_ack": true,
	}
	subjectToken = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	hotkeyToken  = regexp.MustCompile(`^[a-z0-9_-]+$`)
)

type Subject struct {
	Plane       string
	Environment string
	Direction   string
	KeyPrefix   string
	Hotkey      string
	MessageType string
}

func ParseSubject(subject string) (Subject, bool) {
	if rest, ok := strings.CutPrefix(subject, ClientSubjectPrefix+"."); ok {
		tokens := strings.Split(rest, ".")
		if len(tokens) == 3 && subjectToken.MatchString(tokens[0]) && subjectToken.MatchString(tokens[1]) &&
			clientSubjectTypes[tokens[2]] {
			direction := "launcher"
			if tokens[2] == "events" {
				direction = "runtime"
			}
			return Subject{Plane: "client", Environment: tokens[0], Direction: direction, KeyPrefix: tokens[1], MessageType: tokens[2]}, true
		}
	}
	if rest, ok := strings.CutPrefix(subject, OrchestratorSubjectPrefix+"."); ok {
		tokens := strings.Split(rest, ".")
		if len(tokens) == 4 && subjectToken.MatchString(tokens[0]) && hotkeyToken.MatchString(tokens[2]) &&
			((tokens[1] == "orch" && orchestratorTypes[tokens[3]]) || (tokens[1] == "runtime" && runtimeTypes[tokens[3]])) {
			return Subject{Plane: "orchestrator", Environment: tokens[0], Direction: tokens[1], Hotkey: tokens[2], MessageType: tokens[3]}, true
		}
	}
	return Subject{}, false
}

type DecodeOptions struct {
	MessageType string
	Direction   string
}

func Decode(subject string, data []byte, options DecodeOptions) (any, error) {
	payload, err := decodeBytes(data)
	if err != nil {
		return nil, err
	}
	parsed, ok := ParseSubject(subject)
	if !ok {
		return nil, refused(BadSubject, "", subject+" is not an action-run/v1 subject")
	}
	if options.MessageType != "" && options.MessageType != parsed.MessageType {
		return nil, refused(BadSubject, "", "subject carries "+parsed.MessageType+", not "+options.MessageType)
	}
	if options.Direction != "" && options.Direction != parsed.Direction {
		return nil, refused(BadSubject, "", "subject is published by "+parsed.Direction+", not "+options.Direction)
	}
	return validate(parsed.MessageType, payload)
}

func DecodeReply(messageType string, data []byte) (any, error) {
	payload, err := decodeBytes(data)
	if err != nil {
		return nil, err
	}
	if !clientReplyTypes[messageType] {
		return nil, refused(BadSubject, "", "only replies travel without a plane subject")
	}
	return validate(messageType, payload)
}

func Encode(message any) ([]byte, error) {
	encoded, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}
	converted, err := fromJSON(tree)
	if err != nil {
		return nil, err
	}
	payload, ok := converted.(map[string]any)
	if !ok {
		return nil, errors.New("action-run/v1 message must encode to a map")
	}
	messageType, _ := payload["type"].(string)
	if _, known := messageSpecs[messageType]; !known {
		return nil, fmt.Errorf("unknown action-run/v1 message type %q", messageType)
	}
	data := encodeMsgpack(nil, payload)
	decoded, err := decodeBytes(data)
	if err != nil {
		return nil, err
	}
	if _, err := validate(messageType, decoded); err != nil {
		return nil, err
	}
	return data, nil
}

func decodeBytes(data []byte) (map[string]any, error) {
	if len(data) > MaxPayloadBytes {
		return nil, refused(InvalidValue, "", fmt.Sprintf("payload of %d bytes exceeds %d", len(data), MaxPayloadBytes))
	}
	value, err := decodeStrictMsgpack(data)
	if err != nil {
		var decodeErr *decodeError
		if errors.As(err, &decodeErr) {
			return nil, refused(InvalidValue, decodeErr.path, decodeErr.message)
		}
		return nil, err
	}
	payload, ok := value.(map[string]any)
	if !ok {
		return nil, refused(InvalidValue, "", "action-run payload must be a map")
	}
	return payload, nil
}

func validate(messageType string, payload map[string]any) (any, error) {
	if payloadType, ok := payload["type"].(string); ok && payloadType != messageType {
		return nil, refused(TypeMismatch, "type", "payload type "+payloadType+" does not match "+messageType)
	}
	spec := messageSpecs[messageType]
	check := &checker{}
	spec.schema(check, "", payload)
	if len(check.issues) > 0 {
		return nil, &ValidationError{Issues: check.issues}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	value := spec.newValue()
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return nil, fmt.Errorf("action-run/v1 %s does not fit its Go type: %w", messageType, err)
	}
	for _, rule := range spec.rules {
		rule(check, payload, value)
	}
	if len(check.issues) > 0 {
		return nil, &ValidationError{Issues: check.issues}
	}
	return value, nil
}
