package seat

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func (s *seatServe) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	token, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	digest := sha256.Sum256([]byte(token))
	if !found || subtle.ConstantTimeCompare(digest[:], s.ticket) != 1 || !time.Now().Before(s.expires) {
		serve.WriteServeError(response, http.StatusUnauthorized, modelserve.CodeForbidden, "the request does not carry the seat's serve ticket")
		return
	}
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "status" && request.Method == http.MethodGet:
		s.status(response)
	case len(parts) == 2 && parts[0] == "ops" && request.Method == http.MethodPost:
		s.operation(response, request, parts[1])
	case len(parts) == 3 && parts[0] == "datasets" && (request.Method == http.MethodGet || request.Method == http.MethodHead) && !s.head:
		s.dataset(response, request, parts[1], parts[2])
	case len(parts) == 2 && parts[0] == "datasets" && request.Method == http.MethodPut && !s.head:
		s.upload(response, request, parts[1])
	case len(parts) == 2 && parts[0] == "media" && request.Method == http.MethodGet && !s.head:
		s.mediaStream(response, request, parts[1])
	default:
		serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeNotFound, "no such serve-sessions/v1 route")
	}
}

func (s *seatServe) status(response http.ResponseWriter) {
	s.mu.Lock()
	serviceID := s.serviceID
	var attachmentID any
	if s.media != nil {
		attachmentID = s.media.id
	}
	s.mu.Unlock()

	body := map[string]any{"protocol": runcontrol.ServeSessionsProtocol, "seatId": s.host.seat.SeatID,
		"attemptId": s.host.seat.AttemptID, "serviceId": nil, "service": nil,
		"media": map[string]any{"protocol": serveMediaProtocol, "upgrade": modelserve.MediaLinkUpgrade, "attachmentId": attachmentID},

		"store": s.storeStatus()}
	if serviceID != "" {
		body["serviceId"] = serviceID
		body["service"] = s.manager.Status(serviceID)
	}
	s.statusMode(body)
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(body)
}

func (s *seatServe) operation(response http.ResponseWriter, request *http.Request, operation string) {
	if !s.serveOperation(operation) {
		serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeInputInvalid, "a serve seat does not run "+operation)
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maxServeRequestBytes+1))
	if err != nil || len(body) > maxServeRequestBytes {
		serve.WriteServeError(response, http.StatusRequestEntityTooLarge, modelserve.CodeInputInvalid, "the payload is too large")
		return
	}
	payload, failure := s.payload(operation, body)
	if failure != nil {
		serve.WriteServeError(response, http.StatusUnprocessableEntity, failure.Code, failure.Message)
		return
	}
	if operation == modelserve.OperationCall || operation == modelserve.OperationJob {

		s.host.countCall()
	}

	var media *serveMediaSlot
	if operation == modelserve.OperationMediaAttach {
		if media, failure = s.claimMedia(payload); failure != nil {
			status := http.StatusServiceUnavailable
			switch failure.Code {
			case modelserve.CodeBusy:
				status = http.StatusConflict
			case modelserve.CodeInputInvalid:
				status = http.StatusUnprocessableEntity
			}
			serve.WriteServeError(response, status, failure.Code, failure.Message)
			return
		}
		defer s.releaseMedia(media)
	}
	response.Header().Set("Content-Type", "application/x-ndjson")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(response)

	_ = controller.Flush()
	var writeMu sync.Mutex
	line := func(value map[string]any) {
		encoded, err := json.Marshal(value)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = response.Write(append(encoded, '\n'))
		_ = controller.Flush()
	}
	progress := func(value map[string]any) error {
		line(map[string]any{"type": "progress", "progress": value})
		return nil
	}
	failed := func(coded *modelserve.Error) {
		line(map[string]any{"type": "error", "error": map[string]any{"code": coded.Code, "message": coded.Message, "retryable": coded.Retryable}})
	}
	if operation == modelserve.OperationStart && s.serve.Granted() {

		if coded := s.prepareGranted(request.Context(), payload, progress); coded != nil {
			s.forgetService()
			failed(coded)
			return
		}
	}
	auth := modelserve.Authorization{Serve: true}
	if media != nil {
		room, failure := s.awaitMedia(request.Context(), media)
		if failure != nil {
			failed(failure)
			return
		}
		auth.Media = room
	}
	result, err := s.manager.Execute(request.Context(), operation, payload, auth, progress)
	if auth.Media != nil {

		media.room.Finish(result, err)
	}
	if err != nil {
		coded := &modelserve.Error{Code: modelserve.CodeProgramFailed, Message: err.Error(), Retryable: true}
		_ = errors.As(err, &coded)
		if operation == modelserve.OperationStart {
			s.forgetService()
		}
		failed(coded)
		return
	}
	if operation == modelserve.OperationStop {

		s.forgetServiceRecord()
	}
	line(map[string]any{"type": "result", "result": result})
}

func (s *seatServe) payload(operation string, body []byte) (json.RawMessage, *modelserve.Error) {
	invalid := func(format string, args ...any) *modelserve.Error {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: fmt.Sprintf(format, args...)}
	}
	if operation != modelserve.OperationStart {
		var named struct {
			ServiceID *string `json:"serviceId"`
		}
		if err := json.Unmarshal(body, &named); err != nil {
			return nil, invalid("the payload is not a JSON object")
		}
		s.mu.Lock()
		serviceID := s.serviceID
		s.mu.Unlock()
		if named.ServiceID != nil && *named.ServiceID != serviceID {
			return nil, &modelserve.Error{Code: modelserve.CodeNotFound, Message: "this seat serves no service " + *named.ServiceID}
		}
		if named.ServiceID == nil && operation != modelserve.OperationStatus {
			return nil, invalid("serviceId is required")
		}
		if operation == modelserve.OperationJob {
			if refusal := s.jobInputsRefusal(body); refusal != nil {
				return nil, refusal
			}
		}
		return body, nil
	}
	var start struct {
		ServiceID string          `json:"serviceId"`
		Predict   json.RawMessage `json:"predict"`
		Program   *struct {
			Package        string          `json:"package"`
			Version        string          `json:"version"`
			ArtifactSHA256 string          `json:"artifactSha256"`
			Predict        json.RawMessage `json:"predict"`
		} `json:"program"`
		Runtime  string  `json:"runtime"`
		HubGrant *string `json:"hubGrant"`
	}
	if err := json.Unmarshal(body, &start); err != nil {
		return nil, invalid("the serve.start payload is not a JSON object: %v", err)
	}
	if refusal := s.grantRefusal(start.HubGrant); refusal != nil {
		return nil, refusal
	}
	slot := s.host.seat.Slots[0]
	predict := start.Predict
	if start.Program != nil {
		if (start.Program.Package != "" && start.Program.Package != slot.Package) || (start.Program.Version != "" && start.Program.Version != slot.Version) ||
			(start.Program.ArtifactSHA256 != "" && !strings.EqualFold(start.Program.ArtifactSHA256, strings.TrimPrefix(slot.ArtifactSHA256, "sha256:"))) {
			return nil, &modelserve.Error{Code: modelserve.CodeForbidden, Message: "this seat serves " + slot.Package + "@" + slot.Version + " only"}
		}
		if len(predict) == 0 {
			predict = start.Program.Predict
		}
	}
	if start.Runtime != "" && start.Runtime != "container" {
		return nil, &modelserve.Error{Code: modelserve.CodeRuntimeUnavailable, Message: "a Worker serves in a container only"}
	}
	if len(predict) == 0 {
		return nil, invalid("serve.start needs the predict manifest (predict)")
	}
	canonical, err := runcontrol.JCS(predict)
	if err != nil {
		return nil, invalid("the predict manifest is not JSON: %v", err)
	}
	if digest := sha256.Sum256(canonical); hex.EncodeToString(digest[:]) != s.serve.PredictSHA256 {
		return nil, &modelserve.Error{Code: modelserve.CodeForbidden, Message: "the predict manifest is not the one this seat serves (predict_sha256)"}
	}
	manifest, err := modelserve.ParseManifest(predict)
	if err != nil {
		return nil, invalid("the predict manifest: %v", err)
	}
	s.mu.Lock()
	if s.serviceID != "" && s.serviceID != start.ServiceID {
		current := s.serviceID
		s.mu.Unlock()
		return nil, &modelserve.Error{Code: modelserve.CodeBusy, Message: "this seat serves the service " + current}
	}
	claimed := s.serviceID == ""
	if claimed {

		release, err := serve.LockServeKey(s.ctx, filepath.Join(s.scratch, "serve-services"), start.ServiceID, false)
		if err != nil {
			s.mu.Unlock()
			return nil, &modelserve.Error{Code: modelserve.CodeBusy, Retryable: true,
				Message: "another serve seat of this Worker serves the service " + start.ServiceID + ": start it under another serviceId"}
		}
		s.serviceClaim = release
	}
	s.serviceID = start.ServiceID
	s.mu.Unlock()

	unclaim := func() {
		if claimed {
			s.releaseService(start.ServiceID)
		}
	}
	request, err := s.startRequest(start.ServiceID, manifest)
	if err != nil {
		unclaim()
		return nil, invalid("%v", err)
	}
	if start.HubGrant != nil {

		request.HubKey = *start.HubGrant
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		unclaim()
		return nil, invalid("%v", err)
	}

	if !s.serve.Granted() {
		s.recordService(start.ServiceID, predict)
	}
	return encoded, nil
}

func (s *seatServe) startRequest(serviceID string, manifest modelserve.Manifest) (modelserve.StartRequest, error) {
	slot := s.host.seat.Slots[0]
	digest, _ := computehost.NormalizedSHA256(slot.ArtifactSHA256)
	memoryMiB := max(s.host.seat.MemoryBytes>>20, 16)
	if reserved := s.host.spec.Resources.MemoryBytes; reserved > 0 {
		memoryMiB = max(min(memoryMiB, reserved>>20), 16)
	}
	request := modelserve.StartRequest{ServiceID: serviceID, Runtime: "container", IdleSeconds: serveIdleSeconds,
		Program: modelserve.Program{Package: slot.Package, Version: slot.Version, ArtifactSHA256: digest,
			ArtifactURL: slot.RegistryArtifact.URL, Predict: manifest},
		Model: servedModelSource(s.serve.Model), Resources: modelserve.StartResources{MemoryMiB: memoryMiB}}
	if cpu := s.host.spec.Resources.CPUMillis; cpu >= 100 {
		request.Resources.CPUMillis = &cpu
	}
	if len(s.serve.Options) > 0 {
		if err := json.Unmarshal(s.serve.Options, &request.Options); err != nil {
			return modelserve.StartRequest{}, errors.New("the seat's options are not a JSON object")
		}
	}
	return request, nil
}

func (s *seatServe) forgetService() {
	s.mu.Lock()
	serviceID := s.serviceID
	s.mu.Unlock()
	if serviceID == "" {
		return
	}
	if state, _ := s.manager.Status(serviceID)["state"].(string); state == "starting" || state == "ready" || state == "stopping" {
		return
	}
	s.releaseService(serviceID)
}

func (s *seatServe) releaseService(serviceID string) {
	s.mu.Lock()
	var claim func()
	released := s.serviceID == serviceID
	if released {
		s.serviceID = ""
		claim, s.serviceClaim = s.serviceClaim, nil
	}
	s.mu.Unlock()
	if claim != nil {
		claim()
	}
	if released {
		s.forgetServiceRecord()
	}
}

func (s *seatServe) dataset(response http.ResponseWriter, request *http.Request, dataset, versionText string) {
	version, err := strconv.ParseInt(strings.TrimPrefix(versionText, "v"), 10, 64)
	if err != nil || version < 1 {
		serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeNotFound, "no such version")
		return
	}
	file, record, err := s.store.OpenDataset(dataset, version)
	if err != nil {
		serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeNotFound, "this seat keeps no "+dataset+" v"+versionText)
		return
	}
	defer file.Close()
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Beam-Dataset-SHA256", record.SHA256)
	if member := request.URL.Query().Get("path"); member != "" {
		reader, size, mediaType, err := modelserve.DatasetMember(file, member)
		if err != nil {
			serve.WriteServeError(response, http.StatusNotFound, modelserve.CodeNotFound, "the version holds no file "+member)
			return
		}
		response.Header().Set("Content-Type", mediaType)
		response.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if request.Method == http.MethodHead {
			return
		}
		_, _ = io.CopyN(response, reader, size)
		return
	}
	response.Header().Set("Content-Type", record.MediaType)
	http.ServeContent(response, request, "", time.Time{}, file)
}
