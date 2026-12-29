package modelserve

import (
	"context"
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
	"strings"
	"sync"
	"time"
)

const (
	MaxOutputUploads = 4

	MaxFileLinkChars = 4096

	MaxOutputUploadBytes int64 = 64 << 20

	MaxOutputUploadAhead = 15 * time.Minute

	outputUploadRetryDelay = time.Second

	urlInputTimeout = 120 * time.Second

	maxURLInputRedirects = 3
)

type OutputUpload struct {
	URL       string `json:"url"`
	MaxBytes  int64  `json:"maxBytes"`
	ExpiresAt string `json:"expiresAt"`
}

type UploadedFile struct {
	Kind      string `json:"kind"`
	MediaType string `json:"mediaType"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Name      string `json:"name"`
}

type URLFile struct {
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	MediaType string `json:"mediaType"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Name      string `json:"name,omitempty"`
}

func fileKind(raw json.RawMessage) string {
	var value struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(raw, &value)
	return value.Kind
}

func parseURLFile(raw json.RawMessage) (URLFile, error) {
	var file URLFile
	if err := decodeStrict(raw, &file); err != nil {
		return URLFile{}, err
	}
	if err := checkFileLink(file.URL); err != nil {
		return URLFile{}, err
	}
	switch {
	case file.Kind != "url":
		return URLFile{}, errors.New("kind is url")
	case !mediaTypePattern.MatchString(file.MediaType):
		return URLFile{}, errors.New("mediaType is not a concrete media type")
	case file.Bytes < 1:
		return URLFile{}, errors.New("bytes is at least 1")
	case !sha256Pattern.MatchString(file.SHA256):
		return URLFile{}, errors.New("sha256 is 64 lowercase hexadecimal characters")
	case file.Name != "" && (!safeRelativePathWithin(file.Name, 255) || strings.Contains(file.Name, "/")):
		return URLFile{}, errors.New("name is a file name")
	}
	return file, nil
}

func validateOutputUploads(uploads map[string]OutputUpload) error {
	if len(uploads) > MaxOutputUploads {
		return invalidf("outputUploads lists at most %d fields", MaxOutputUploads)
	}
	for _, field := range sortedNames(uploads) {
		upload := uploads[field]
		if !fieldNamePattern.MatchString(field) {
			return invalidf("outputUploads: %q is not a field name", field)
		}
		if err := checkFileLink(upload.URL); err != nil {
			return invalidf("outputUploads.%s: %v", field, err)
		}
		if upload.MaxBytes < 1 || upload.MaxBytes > MaxOutputUploadBytes {
			return invalidf("outputUploads.%s: maxBytes is within 1 and %d", field, MaxOutputUploadBytes)
		}
		if _, err := time.Parse(time.RFC3339, upload.ExpiresAt); err != nil {
			return invalidf("outputUploads.%s: expiresAt is an RFC 3339 time", field)
		}
	}
	return nil
}

func checkFileLink(link string) error {
	if len(link) > MaxFileLinkChars || !strings.HasPrefix(link, "https://") {
		return fmt.Errorf("url is an https:// link of at most %d characters", MaxFileLinkChars)
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("url is an https:// link with a host and no user information")
	}
	return nil
}

func linkHost(link string) string {
	if parsed, err := url.Parse(link); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return "the link"
}

func linkError(err error) string {
	for {
		var linked *url.Error
		if !errors.As(err, &linked) {
			return err.Error()
		}
		err = linked.Err
	}
}

func downloadClient(client *http.Client) *http.Client {
	copied := *client
	own := client.CheckRedirect
	copied.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) > maxURLInputRedirects {
			return fmt.Errorf("more than %d redirects", maxURLInputRedirects)
		}
		if request.URL.Scheme != "https" {
			return errors.New("a redirect leaves https")
		}
		if own != nil {
			return own(request, via)
		}
		return nil
	}
	return &copied
}

func uploadClient(client *http.Client) *http.Client {
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

var errCallCancelled = errors.New("the request was cancelled")

func callStopped(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	if errors.Is(context.Cause(ctx), errCallCancelled) {
		return failf(CodeProgramFailed, false, "the request was cancelled")
	}
	return ctx.Err()
}

func (files *callFiles) download(site SchemaField, index int, label string, raw json.RawMessage) (json.RawMessage, error) {
	if files.client == nil {
		return nil, invalidf("input field %s: this agent reads no file by URL", label)
	}
	ref, err := parseURLFile(raw)
	if err != nil {
		return nil, invalidf("input field %s: file: %v", label, err)
	}
	if !mediaTypeAllowed(site.File.MediaTypes, ref.MediaType) {
		return nil, invalidf("input field %s: media type %s is not one of %s", label, ref.MediaType, strings.Join(site.File.MediaTypes, ", "))
	}
	if limit := callFileRefLimit(site.File); ref.Bytes > limit {
		return nil, invalidf("input field %s: the file exceeds %d bytes", label, limit)
	}
	unavailable := func(reason string) error {
		if stopped := callStopped(files.ctx); stopped != nil {
			return stopped
		}
		return failf(CodeInputUnavailable, true, "input field %s from %s: %s", label, linkHost(ref.URL), reason)
	}
	corrupt := func(format string, args ...any) error {
		return failf(CodeInputCorrupt, true, "input field %s from %s: %s", label, linkHost(ref.URL), fmt.Sprintf(format, args...))
	}
	ctx, cancel := context.WithTimeout(files.ctx, urlInputTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.URL, nil)
	if err != nil {
		return nil, unavailable("the link is not a request")
	}
	response, err := downloadClient(files.client).Do(request)
	if err != nil {
		return nil, unavailable(linkError(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, unavailable(fmt.Sprintf("HTTP %d", response.StatusCode))
	}
	if response.ContentLength >= 0 && response.ContentLength != ref.Bytes {
		return nil, corrupt("the answer holds %d bytes, not %d", response.ContentLength, ref.Bytes)
	}
	name := files.inputName(site, index, ref.Name)
	root, err := os.OpenRoot(filepath.Join(files.work, rpcDir))
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "open the rpc folder: %v", err)
	}
	defer root.Close()
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "write input field %s: %v", label, err)
	}
	files.written = append(files.written, name)
	hash := sha256.New()
	body := &readError{reader: io.LimitReader(response.Body, ref.Bytes+1)}
	written, copyErr := io.Copy(io.MultiWriter(file, hash), body)
	closeErr := file.Close()
	switch {
	case body.err != nil:
		return nil, unavailable(linkError(body.err))
	case copyErr != nil || closeErr != nil:
		return nil, failf(CodeProgramFailed, true, "write input field %s: %v", label, errors.Join(copyErr, closeErr))
	case written > ref.Bytes:
		return nil, corrupt("the file holds more than %d bytes", ref.Bytes)
	case written < ref.Bytes:
		return nil, corrupt("the file holds %d bytes, not %d", written, ref.Bytes)
	case hex.EncodeToString(hash.Sum(nil)) != ref.SHA256:
		return nil, corrupt("the file's SHA-256 is not the one sent")
	}
	return json.Marshal(programFile{Path: rpcDir + "/" + name, MediaType: ref.MediaType, Name: ref.Name})
}

type readError struct {
	reader io.Reader
	err    error
}

func (r *readError) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

type uploadTarget struct {
	url      string
	maxBytes int64
	expires  time.Time
}

func (m *Manager) outputTargets(output json.RawMessage, uploads map[string]OutputUpload) (map[string]uploadTarget, error) {
	if len(uploads) == 0 {
		return nil, nil
	}
	if m.fileClient == nil {
		return nil, invalidf("this agent uploads no output file (outputUploads)")
	}
	sites, err := fileSites(output)
	if err != nil {
		return nil, invalidf("the operation's output schema: %v", err)
	}
	files := map[string]bool{}
	for _, site := range sites {
		if !site.Item {
			files[site.Field] = true
		}
	}
	now := m.now()
	targets := make(map[string]uploadTarget, len(uploads))
	for _, field := range sortedNames(uploads) {
		upload := uploads[field]
		if !files[field] {
			return nil, invalidf("outputUploads.%s is not a file field of the operation's output", field)
		}
		expires, err := time.Parse(time.RFC3339, upload.ExpiresAt)
		if err != nil || !expires.After(now) || expires.Sub(now) > MaxOutputUploadAhead {
			return nil, invalidf("outputUploads.%s: expiresAt is in the future, at most %s ahead", field, MaxOutputUploadAhead)
		}
		targets[field] = uploadTarget{url: upload.URL, maxBytes: upload.MaxBytes, expires: expires}
	}
	return targets, nil
}

type pendingUpload struct {
	*checkedOutput
	target uploadTarget
	sha256 string
}

func (files *callFiles) prepareUpload(site SchemaField, raw json.RawMessage, target uploadTarget) (*pendingUpload, error) {
	limit := target.maxBytes
	if site.File.MaxBytes != nil && *site.File.MaxBytes < limit {
		limit = *site.File.MaxBytes
	}
	output, err := files.openOutput(site, -1, raw, limit)
	if err != nil {
		return nil, err
	}
	if output.size == 0 {
		_ = output.file.Close()
		return nil, failf(CodeProgramFailed, false, "output field %s: the file is empty", output.label)
	}
	hash := sha256.New()
	if read, err := io.Copy(hash, io.NewSectionReader(output.file, 0, output.size)); err != nil || read != output.size {
		_ = output.file.Close()
		return nil, failf(CodeProgramFailed, false, "output field %s: the file cannot be read", output.label)
	}
	return &pendingUpload{checkedOutput: output, target: target, sha256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func (files *callFiles) uploadAll(uploads []*pendingUpload) (map[string]json.RawMessage, error) {
	errs := make([]error, len(uploads))
	var group sync.WaitGroup
	for index, upload := range uploads {
		group.Go(func() { errs[index] = files.upload(upload) })
	}
	group.Wait()
	values := make(map[string]json.RawMessage, len(uploads))
	for index, upload := range uploads {
		if errs[index] != nil {
			return nil, errs[index]
		}
		values[upload.field], _ = json.Marshal(UploadedFile{Kind: "uploaded", MediaType: upload.mediaType, Bytes: upload.size, SHA256: upload.sha256, Name: upload.name})
	}
	return values, nil
}

func (files *callFiles) upload(upload *pendingUpload) error {
	failed := func(reason string) error {
		return failf(CodeOutputUploadFailed, true, "output field %s to %s: %s", upload.label, linkHost(upload.target.url), reason)
	}
	ctx, cancel := context.WithDeadline(files.ctx, upload.target.expires)
	defer cancel()
	client := uploadClient(files.client)
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			if stopped := callStopped(files.ctx); stopped != nil {
				return stopped
			}
			return failed("the upload target expired")
		}
		retry, err := upload.put(ctx, client)
		if err == nil {
			return nil
		}
		if stopped := callStopped(files.ctx); stopped != nil {
			return stopped
		}
		if ctx.Err() != nil {
			return failed("the upload target expired")
		}
		if !retry || attempt == 2 {
			return failed(err.Error())
		}
		timer := time.NewTimer(outputUploadRetryDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

func (upload *pendingUpload) put(ctx context.Context, client *http.Client) (retry bool, err error) {
	body := func() io.ReadCloser {
		return io.NopCloser(io.NewSectionReader(upload.file, 0, upload.size))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, upload.target.url, body())
	if err != nil {
		return false, errors.New("the link is not a request")
	}
	request.ContentLength = upload.size
	request.GetBody = func() (io.ReadCloser, error) { return body(), nil }
	request.Header.Set("Content-Type", upload.mediaType)
	response, err := client.Do(request)
	if err != nil {
		return true, errors.New(linkError(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return false, nil
	case response.StatusCode >= 500:
		return true, fmt.Errorf("HTTP %d", response.StatusCode)
	default:
		return false, fmt.Errorf("HTTP %d", response.StatusCode)
	}
}
