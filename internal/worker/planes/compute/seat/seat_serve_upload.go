package seat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

const (
	codeServeInputTooLarge = "serve_input_too_large"

	codeServeInputCorrupt = "serve_input_corrupt"

	serveUploadDefaultName = "input"

	maxServeFileName = 255
)

var (
	serveMediaTypePattern = regexp.MustCompile(`^[a-z]+/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
	serveSHA256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type serveVersionRecord struct {
	modelserve.DatasetVersion
	Name string `json:",omitempty"`
}

func (store *serveStore) usage() (limit, used int64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.quota, store.used() + store.pending
}

func (store *serveStore) reserve(size int64) (release func(), free int64, ok bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	free = store.quota - store.used() - store.pending
	if store.quota <= 0 || size > free {
		return nil, max(free, 0), false
	}
	store.pending += size
	released := false
	return func() {
		store.mu.Lock()
		defer store.mu.Unlock()
		if !released {
			released = true
			store.pending -= size
		}
	}, free, true
}

func (store *serveStore) keepUpload(temporary string, record serveVersionRecord) (modelserve.DatasetVersion, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	record.Version = store.next(record.Dataset)

	record.Confidential = false
	target := store.versionPath(record.Dataset, record.Version)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return modelserve.DatasetVersion{}, err
	}
	if err := os.Link(temporary, target); err != nil {
		return modelserve.DatasetVersion{}, err
	}
	encoded, _ := json.Marshal(record)
	if err := writeAtomicJSONBytes(target+".json", encoded); err != nil {
		_ = os.Remove(target)
		return modelserve.DatasetVersion{}, err
	}
	return record.DatasetVersion, nil
}

func (s *seatServe) storeStatus() any {
	if s.head || s.store == nil {
		return nil
	}
	limit, used := s.store.usage()
	return map[string]any{"limitBytes": limit, "usedBytes": used}
}

func (s *seatServe) upload(response http.ResponseWriter, request *http.Request, dataset string) {
	invalid := func(format string, args ...any) {
		serve.WriteServeError(response, http.StatusBadRequest, modelserve.CodeInputInvalid, fmt.Sprintf(format, args...))
	}
	if !serveDatasetName.MatchString(dataset) {
		invalid("the dataset name is invalid (%s)", serveDatasetName.String())
		return
	}
	name := serveUploadDefaultName
	if header := request.Header.Get("X-Beam-File-Name"); header != "" {
		decoded, err := url.PathUnescape(header)
		if err != nil || !serveFileName(decoded) {
			invalid("X-Beam-File-Name is not a percent-encoded file name")
			return
		}
		name = decoded
	}
	mediaType := request.Header.Get("Content-Type")
	if !serveMediaTypePattern.MatchString(mediaType) {
		invalid("Content-Type must be the file's concrete media type")
		return
	}
	declared := request.Header.Get("X-Beam-Dataset-SHA256")
	if declared != "" && !serveSHA256Pattern.MatchString(declared) {
		invalid("X-Beam-Dataset-SHA256 is not a lowercase hex SHA-256")
		return
	}
	size := request.ContentLength
	if size < 0 {
		serve.WriteServeError(response, http.StatusLengthRequired, modelserve.CodeInputInvalid, "an upload needs its Content-Length")
		return
	}
	if size == 0 {
		invalid("the file is empty")
		return
	}

	release, free, ok := s.store.reserve(size)
	if !ok {
		response.Header().Set("Connection", "close")
		serve.WriteServeError(response, http.StatusRequestEntityTooLarge, codeServeInputTooLarge,
			fmt.Sprintf("the file is %d bytes and the seat's store has %d free (its scratch reservation)", size, free))
		return
	}

	defer release()
	directory := filepath.Join(s.store.directory, serveUploadDirectory)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		writeServeStoreFailure(response)
		return
	}
	temporary, err := os.CreateTemp(directory, "upload-*")
	if err != nil {
		writeServeStoreFailure(response)
		return
	}

	defer os.Remove(temporary.Name())
	hash := sha256.New()

	destination := &recordingWriter{writer: io.Writer(temporary)}
	if s.store.wrapUploadWriter != nil {
		destination.writer = s.store.wrapUploadWriter(destination.writer)
	}

	written, copyErr := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(request.Body, size+1))
	closeErr := temporary.Close()
	digest := hex.EncodeToString(hash.Sum(nil))
	switch {
	case destination.err != nil || closeErr != nil:
		writeServeStoreFailure(response)
		return
	case written != size || (copyErr != nil && !errors.Is(copyErr, io.EOF)):
		serve.WriteServeError(response, http.StatusUnprocessableEntity, codeServeInputCorrupt,
			fmt.Sprintf("the body is not the %d bytes its Content-Length declares", size))
		return
	case declared != "" && digest != declared:
		serve.WriteServeError(response, http.StatusUnprocessableEntity, codeServeInputCorrupt, "the file's SHA-256 is not X-Beam-Dataset-SHA256")
		return
	}
	version, err := s.store.keepUpload(temporary.Name(), serveVersionRecord{Name: name, DatasetVersion: modelserve.DatasetVersion{
		Dataset: dataset, SHA256: digest, SizeBytes: size, MediaType: mediaType}})
	if err != nil {
		writeServeStoreFailure(response)
		return
	}

	release()
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(response).Encode(map[string]any{"dataset": version.Dataset, "version": version.Version,
		"size": version.SizeBytes, "sha256": version.SHA256, "mediaType": version.MediaType, "name": name})
}

type recordingWriter struct {
	writer io.Writer
	err    error
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err != nil && w.err == nil {
		w.err = err
	}
	return n, err
}

func writeServeStoreFailure(response http.ResponseWriter) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(http.StatusInternalServerError)
	_, _ = response.Write(serve.ServeErrorBody(modelserve.CodeProgramFailed, "the seat cannot store the file", true))
}

func serveFileName(name string) bool {
	if name == "" || len(name) > maxServeFileName || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return false
	}
	if !utf8.ValidString(name) {
		return false
	}
	return !strings.ContainsFunc(name, unicode.IsControl)
}

func (s *seatServe) jobInputsRefusal(body []byte) *modelserve.Error {
	var job struct {
		Inputs map[string]struct {
			Kind    string          `json:"kind"`
			Version json.RawMessage `json:"version"`
		} `json:"inputs"`
	}
	if err := json.Unmarshal(body, &job); err != nil {

		return nil
	}
	for field, input := range job.Inputs {
		switch {
		case input.Kind == "inline":
		case input.Kind == "dataset" && s.head:
			return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: "input field " + field + ": a head seat keeps no datasets"}
		case input.Kind == "dataset" && (len(input.Version) == 0 || string(input.Version) == "null"):
			return &modelserve.Error{Code: modelserve.CodeInputInvalid,
				Message: "input field " + field + ": a dataset input names the version this seat's store keeps (version)"}
		case input.Kind == "dataset":
		default:
			return &modelserve.Error{Code: modelserve.CodeForbidden, Message: "input field " + field +
				": a Worker job reads inline files or a version of its seat's store only (PG-D8), never a " + input.Kind + " file"}
		}
	}
	return nil
}
