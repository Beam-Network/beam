package runcontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

const (
	BadSubject          = "bad_subject"
	TypeMismatch        = "type_mismatch"
	UnknownField        = "unknown_field"
	MissingField        = "missing_field"
	InvalidValue        = "invalid_value"
	LimitsExceeded      = "limits_exceeded"
	LifetimeMismatch    = "lifetime_mismatch"
	SecretsNotSupported = "secrets_not_supported"
	TransportMismatch   = "transport_mismatch"
	AuthorNotPermitted  = "author_not_permitted"

	ReferenceUnknown = "reference_unknown"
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
	return "run contract payload refused: " + strings.Join(parts, "; ")
}

type Subject struct {
	Environment string
	Direction   string
	Hotkey      string
	MessageType string
}

type DecodeOptions struct {
	MessageType string
	Direction   string
}

func refused(code, path, message string) error {
	return &ValidationError{Issues: []Issue{{Code: code, Path: path, Message: message}}}
}

var (
	runtimeToOrchRunTypes = []string{"seat_offer", "run_key_register_ack", "log_relay_ack", "seat_provisioned_ack", "seat_offer_rejected_ack", "seat_runtime_ack",
		"relay_offer", "relay_release", "relay_provisioned_ack", "relay_offer_rejected_ack", "relay_route", "relay_usage_ack", "models_grant_ack"}
	orchToRuntimeRunTypes = []string{"seat_provisioned", "seat_offer_rejected", "run_key_register", "log_relay", "seat_runtime", "relay_provisioned", "relay_offer_rejected", "relay_route_ack", "relay_usage", "models_grant"}
	engineToHostTypes     = []string{"seat_start", "seat_stop", "task_invoke", "task_cancel", "task_stop", "session_signal", "transfer_source", "seat_streams", "publish_held", "clone_export", "clone_import", "audit_export", "seat_heartbeat_ack"}
	hostToEngineTypes     = []string{"seat_ack", "task_ack", "publish_held_ack", "seat_heartbeat", "seat_progress"}

	agentSeatTypes = []string{"publish_held", "publish_held_ack"}

	subjectTypes = map[string][]string{
		"runtime": append(append([]string{}, runtimeToOrchRunTypes...), planeTypes(engineToHostTypes)...),
		"orch":    append(append([]string{}, orchToRuntimeRunTypes...), planeTypes(hostToEngineTypes)...),
	}
	subjectToken = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	hotkeyToken  = regexp.MustCompile(`^[a-z0-9_-]+$`)
)

func planeTypes(types []string) []string {
	var out []string
	for _, messageType := range types {
		if !slices.Contains(agentSeatTypes, messageType) {
			out = append(out, messageType)
		}
	}
	return out
}

func ParseSubject(subject string) (Subject, bool) {
	rest, ok := strings.CutPrefix(subject, OrchestratorSubjectPrefix+".")
	if !ok {
		return Subject{}, false
	}
	tokens := strings.Split(rest, ".")
	if len(tokens) != 4 || !subjectToken.MatchString(tokens[0]) || !hotkeyToken.MatchString(tokens[2]) {
		return Subject{}, false
	}
	if !slices.Contains(subjectTypes[tokens[1]], tokens[3]) {
		return Subject{}, false
	}
	return Subject{Environment: tokens[0], Direction: tokens[1], Hotkey: tokens[2], MessageType: tokens[3]}, true
}

func BuildSubject(environment, direction, hotkey, messageType string) string {
	return OrchestratorSubjectPrefix + "." + environment + "." + direction + "." + strings.ToLower(hotkey) + "." + messageType
}

type spec struct {
	schema   node
	newValue func() any
}

func newOf[T any]() func() any { return func() any { return new(T) } }

var (
	runOrchSpecs = map[string]spec{
		"seat_offer":               {seatOfferSchema, newOf[SeatOffer]()},
		"run_key_register_ack":     {runKeyRegisterAckSchema, newOf[RunKeyRegisterAck]()},
		"log_relay_ack":            {logRelayAckSchema, newOf[LogRelayAck]()},
		"seat_provisioned_ack":     {seatProvisionedAckSchema, newOf[SeatProvisionedAck]()},
		"seat_offer_rejected_ack":  {seatOfferRejectedAckSchema, newOf[SeatOfferRejectedAck]()},
		"seat_runtime_ack":         {seatRuntimeAckSchema, newOf[SeatRuntimeAck]()},
		"seat_provisioned":         {seatProvisionedSchema, newOf[SeatProvisioned]()},
		"seat_offer_rejected":      {seatOfferRejectedSchema, newOf[SeatOfferRejected]()},
		"run_key_register":         {runKeyRegisterSchema, newOf[RunKeyRegister]()},
		"log_relay":                {logRelaySchema, newOf[LogRelay]()},
		"seat_runtime":             {seatRuntimeSchema, newOf[SeatRuntime]()},
		"relay_offer":              {relayOfferSchema, newOf[RelayOffer]()},
		"relay_release":            {relayReleaseSchema, newOf[RelayRelease]()},
		"relay_provisioned_ack":    {relayProvisionedAckSchema, newOf[RelayProvisionedAck]()},
		"relay_offer_rejected_ack": {relayOfferRejectedAckSchema, newOf[RelayOfferRejectedAck]()},
		"relay_provisioned":        {relayProvisionedSchema, newOf[RelayProvisioned]()},
		"relay_offer_rejected":     {relayOfferRejectedSchema, newOf[RelayOfferRejected]()},
		"relay_route":              {relayRouteSchema, newOf[RelayRoute]()},
		"relay_route_ack":          {relayRouteAckSchema, newOf[RelayRouteAck]()},
		"relay_usage":              {relayUsageSchema, newOf[RelayUsage]()},
		"relay_usage_ack":          {relayUsageAckSchema, newOf[RelayUsageAck]()},
		"models_grant":             {modelsGrantSchema, newOf[ModelsGrant]()},
		"models_grant_ack":         {modelsGrantAckSchema, newOf[ModelsGrantAck]()},
	}
	memberHostSpecs = map[string]spec{
		"seat_start":         {seatStartSchema, newOf[SeatStart]()},
		"seat_stop":          {seatStopSchema, newOf[SeatStop]()},
		"task_invoke":        {taskInvokeSchema, newOf[TaskInvoke]()},
		"task_cancel":        {taskCancelSchema, newOf[TaskCancel]()},
		"task_stop":          {taskStopSchema, newOf[TaskStop]()},
		"session_signal":     {sessionSignalSchema, newOf[SessionSignal]()},
		"transfer_source":    {transferSourceSchema, newOf[TransferSource]()},
		"seat_streams":       {seatStreamsSchema, newOf[SeatStreams]()},
		"publish_held":       {publishHeldSchema, newOf[PublishHeld]()},
		"clone_export":       {cloneExportSchema, newOf[CloneExport]()},
		"clone_import":       {cloneImportSchema, newOf[CloneImport]()},
		"audit_export":       {auditExportSchema, newOf[AuditExport]()},
		"seat_heartbeat_ack": {seatHeartbeatAckSchema, newOf[SeatHeartbeatAck]()},
		"seat_ack":           {seatAckSchema, newOf[SeatAck]()},
		"task_ack":           {taskAckSchema, newOf[TaskAck]()},
		"publish_held_ack":   {publishHeldAckSchema, newOf[PublishHeldAck]()},
		"seat_heartbeat":     {seatHeartbeatSchema, newOf[SeatHeartbeat]()},
		"seat_progress":      {seatProgressSchema, newOf[SeatProgress]()},
	}
	hostFrameTypes = map[string]func() any{
		FrameInit:                 newOf[FrameInitMessage](),
		FrameVersionAvailable:     newOf[FrameVersionAvailableMessage](),
		FrameStepOpen:             newOf[FrameStepOpenMessage](),
		FrameMergeRequest:         newOf[FrameMergeRequestMessage](),
		FrameStepClosed:           newOf[FrameStepClosedMessage](),
		FrameDataGranted:          newOf[FrameDataGrantedMessage](),
		FrameControl:              newOf[FrameControlMessage](),
		FrameContributionObserved: newOf[FrameContributionObservedMessage](),
		FrameShutdown:             newOf[FrameShutdownMessage](),
	}
	programFrameTypes = map[string]func() any{
		FrameReady:            newOf[FrameReadyMessage](),
		FrameStepResult:       newOf[FrameStepResultMessage](),
		FrameMergeResult:      newOf[FrameMergeResultMessage](),
		FrameVersionInstalled: newOf[FrameVersionInstalledMessage](),
		FrameScore:            newOf[FrameScoreMessage](),
		FrameMetrics:          newOf[FrameMetricsMessage](),
		FrameLog:              newOf[FrameLogMessage](),
		FrameFailed:           newOf[FrameFailedMessage](),
	}
	documentSpecs = map[string]spec{
		"artifact_ref":     {artifactRef, newOf[ArtifactRef]()},
		"transfer_request": {transferRequestSchema, newOf[TransferRequest]()},
		"delivery_request": {deliveryRequestSchema, newOf[DeliveryRequest]()},
	}
	entrySpec  = spec{entrySchema, newOf[Entry]()}
	recordSpec = spec{recordSchema, newOf[Record]()}
)

var errPlanOutOfScope = errors.New("runcontrol: the distributed-run/v1 plan is not validated by this package")

func Decode(subject string, data []byte, options DecodeOptions) (any, error) {
	payload, err := decodeMsgpack(data)
	if err != nil {
		return nil, err
	}
	parsed, ok := ParseSubject(subject)
	if !ok {
		return nil, refused(BadSubject, "", subject+" is not a run plane subject")
	}
	if options.MessageType != "" && options.MessageType != parsed.MessageType {
		return nil, refused(BadSubject, "", "subject carries "+parsed.MessageType+", not "+options.MessageType)
	}
	if options.Direction != "" && options.Direction != parsed.Direction {
		return nil, refused(BadSubject, "", "subject is published by "+parsed.Direction+", not "+options.Direction)
	}
	return validate(planeSpec(parsed.MessageType), "type", parsed.MessageType, payload, len(data), MaxPayloadBytes, true)
}

func planeSpec(messageType string) spec {
	if found, ok := runOrchSpecs[messageType]; ok {
		return found
	}
	return memberHostSpecs[messageType]
}

func decodeMsgpack(data []byte) (any, error) {
	if len(data) > MaxPayloadBytes {
		return nil, refused(InvalidValue, "", fmt.Sprintf("%d bytes exceed %d", len(data), MaxPayloadBytes))
	}
	payload, err := actionrun.DecodeStrictMsgpack(data)
	if err != nil {
		var decodeErr *actionrun.DecodeError
		if errors.As(err, &decodeErr) {
			return nil, refused(InvalidValue, decodeErr.Path(), decodeErr.Error())
		}
		return nil, refused(InvalidValue, "", "payload refused: "+err.Error())
	}
	return payload, nil
}

func Encode(message any) ([]byte, error) {
	payload, err := goToTree(message)
	if err != nil {
		return nil, err
	}
	messageType, _ := dict(payload)["type"].(string)
	if slices.Contains(agentSeatTypes, messageType) {
		return nil, fmt.Errorf("runcontrol: %s is exchanged by agent seats only, never on the orchestrator plane", messageType)
	}
	if _, known := runOrchSpecs[messageType]; !known {
		if _, known := memberHostSpecs[messageType]; !known {
			return nil, fmt.Errorf("runcontrol: %q is not a run plane message type", messageType)
		}
	}
	data := actionrun.EncodeMsgpack(payload)
	decoded, err := decodeMsgpack(data)
	if err != nil {
		return nil, err
	}
	if _, err := validate(planeSpec(messageType), "type", messageType, decoded, len(data), MaxPayloadBytes, true); err != nil {
		return nil, err
	}
	return data, nil
}

func DecodeHostFrame(line []byte) (any, error) { return decodeFrame("host", line) }

func DecodeProgramFrame(line []byte) (any, error) { return decodeFrame("program", line) }

func decodeFrame(direction string, line []byte) (any, error) {
	payload, err := parseJSON(line)
	if err != nil {
		return nil, err
	}
	frameType, _ := dict(payload)["type"].(string)
	return validateFrame(direction, frameType, payload)
}

func validateFrame(direction, frameType string, payload any) (any, error) {
	types, schema := hostFrameTypes, hostFrameSchema
	if direction == "program" {
		types, schema = programFrameTypes, programFrameSchema
	} else {
		direction = "host"
	}
	if frameType != "" {
		if _, ok := types[frameType]; !ok {
			return nil, refused(TypeMismatch, "type", frameType+" is not a "+direction+" frame")
		}
	}
	newValue := func() any {
		frameType, _ := dict(payload)["type"].(string)
		return types[frameType]()
	}
	return validate(spec{schema, newValue}, "type", frameType, payload, actionrun.JSONSize(payload), MaxFrameBytes, false)
}

func EncodeFrame(frame any) ([]byte, error) {
	data, err := marshalJSON(frame)
	if err != nil {
		return nil, err
	}
	payload, err := parseJSONTree(data)
	if err != nil {
		return nil, err
	}
	frameType, _ := dict(payload)["type"].(string)
	direction := "host"
	if _, ok := programFrameTypes[frameType]; ok {
		direction = "program"
	} else if _, ok := hostFrameTypes[frameType]; !ok {
		return nil, fmt.Errorf("runcontrol: %q is not a member-run/v3 frame type", frameType)
	}
	if _, err := validateFrame(direction, frameType, payload); err != nil {
		return nil, err
	}
	return data, nil
}

func EncodeEntry(entry Entry) ([]byte, error) {
	data, err := marshalJSON(entry)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeEntry(data); err != nil {
		return nil, err
	}
	return data, nil
}

func DecodeEntry(body []byte) (*Entry, error) {
	payload, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	kind, named := dict(payload)["kind"].(string)
	if _, known := entryKinds[kind]; named && !known {
		return nil, refused(TypeMismatch, "", kind+" is not a run-log/v1 entry kind")
	}
	value, err := validate(entrySpec, "kind", kind, payload, actionrun.JSONSize(payload), MaxEntryBytes, false)
	if err != nil {
		return nil, err
	}
	return value.(*Entry), nil
}

func ValidateJSON(contract, messageType, direction string, data []byte) (any, error) {
	payload, err := parseJSON(data)
	if err != nil {
		return nil, err
	}
	switch contract {
	case RunOrchSchemaVersion:
		return nil, refused(BadSubject, "", messageType+" travels on a plane subject")
	case MemberHostSchemaVersion:
		if direction != "" {
			var allowed []string
			switch direction {
			case "engine":
				allowed = engineToHostTypes
			case "host":
				allowed = hostToEngineTypes
			}
			if !slices.Contains(allowed, messageType) {
				return nil, refused(TypeMismatch, "type", messageType+" is not sent by "+direction)
			}
		}
		found, ok := memberHostSpecs[messageType]
		if !ok {
			return nil, refused(TypeMismatch, "", messageType+" is not a member-host/v1 message type")
		}
		return validate(found, "type", messageType, payload, actionrun.JSONSize(payload), MaxPayloadBytes, false)
	case MemberRunProtocol:
		return validateFrame(direction, messageType, payload)
	case RunLogSchemaVersion:
		if messageType == "record" {
			return validate(recordSpec, "kind", messageType, payload, actionrun.JSONSize(payload), MaxPayloadBytes, false)
		}
		if _, ok := entryKinds[messageType]; !ok {
			return nil, refused(TypeMismatch, "", messageType+" is not a run-log/v1 message type")
		}
		return validate(entrySpec, "kind", messageType, payload, actionrun.JSONSize(payload), MaxEntryBytes, false)
	case DistributedRunSchemaVersion:
		if messageType == "plan" {
			return nil, errPlanOutOfScope
		}
		found, ok := documentSpecs[messageType]
		if !ok {
			return nil, refused(TypeMismatch, "", messageType+" is not a distributed-run/v1 message type")
		}
		return validate(found, "", messageType, payload, actionrun.JSONSize(payload), MaxPayloadBytes, false)
	}
	return nil, fmt.Errorf("runcontrol: %q is not a run contract in scope", contract)
}

func validate(found spec, typeField, messageType string, payload any, size, bound int, msgpack bool) (any, error) {
	if typeField != "" && messageType != "" {
		if value, ok := dict(payload)[typeField].(string); ok && value != messageType {
			return nil, refused(TypeMismatch, typeField, fmt.Sprintf("payload %s %s does not match %s", typeField, value, messageType))
		}
	}
	if actionrun.NestsDeeperThan(payload, MaxDepth) {
		return nil, refused(InvalidValue, "", fmt.Sprintf("nesting deeper than %d levels", MaxDepth))
	}
	if size > bound {
		return nil, refused(InvalidValue, "", fmt.Sprintf("%d bytes exceed %d", size, bound))
	}
	check := &checker{msgpack: msgpack}
	found.schema(check, "", payload)
	if len(check.issues) > 0 {
		return nil, &ValidationError{Issues: check.issues}
	}
	data, err := marshalJSON(payload)
	if err != nil {
		return nil, err
	}
	value := found.newValue()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return nil, fmt.Errorf("runcontrol: a valid %s does not fit its Go type: %w", messageType, err)
	}
	return value, nil
}

func parseJSON(data []byte) (any, error) {
	if len(data) > MaxPayloadBytes {
		return nil, refused(InvalidValue, "", fmt.Sprintf("%d bytes exceed %d", len(data), MaxPayloadBytes))
	}
	return parseJSONTree(data)
}

func parseJSONTree(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, refused(InvalidValue, "", "not JSON: "+err.Error())
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, refused(InvalidValue, "", "trailing data after the JSON value")
	}
	converted, err := actionrun.FromJSON(tree)
	if err != nil {
		return nil, refused(InvalidValue, "", "number out of range: "+err.Error())
	}
	return converted, nil
}

func goToTree(value any) (any, error) {
	data, err := marshalJSON(value)
	if err != nil {
		return nil, err
	}
	return parseJSONTree(data)
}

func marshalJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
