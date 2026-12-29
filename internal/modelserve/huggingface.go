package modelserve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Progress func(map[string]any)

type HuggingFace struct {
	Directory string

	Endpoint string
	Client   *http.Client

	Token string
	Now   func() time.Time

	IdleTimeout time.Duration

	HubOrigins []string

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex
}

type Hub struct {
	Source   string
	Endpoint string
	Token    string
}

func HubOf(model ModelSource) Hub {
	return Hub{Source: model.Source, Endpoint: model.Endpoint}
}

type hubAccess struct {
	source, endpoint, token string
	client                  *http.Client
}

func (hf *HuggingFace) access(hub Hub) (hubAccess, error) {
	client := hf.Client
	if client == nil {
		client = http.DefaultClient
	}
	switch hub.Source {
	case "", "huggingface":

		if endpoint := strings.TrimRight(hub.Endpoint, "/"); endpoint != "" && endpoint != hf.Endpoint {
			return hubAccess{}, failf(CodeInputInvalid, false, "a huggingface model takes no endpoint")
		}
		token := hub.Token
		if token == "" {
			token = hf.Token
		}
		return hubAccess{source: "huggingface", endpoint: hf.Endpoint, token: token, client: client}, nil
	case "beam-hub":
		if !validHubOrigin(hub.Endpoint) {
			return hubAccess{}, failf(CodeInputInvalid, false, "the Beam Hub endpoint must be an https origin")
		}
		if !contains(hf.HubOrigins, hub.Endpoint) {
			return hubAccess{}, failf(CodeForbidden, false, "this host does not download from the Beam Hub %s (allowed Hubs: %s)", hub.Endpoint, EnvHubOrigins)
		}
		endpointHost := ""
		if parsed, err := url.Parse(hub.Endpoint); err == nil {
			endpointHost = parsed.Host
		}
		httpsOnly := *client
		httpsOnly.CheckRedirect = func(request *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if request.URL.Scheme != "https" {
				return errors.New("a Beam Hub download redirects to https only")
			}

			if !strings.EqualFold(request.URL.Host, endpointHost) {
				request.Header.Del("Authorization")
			}
			return nil
		}
		return hubAccess{source: "beam-hub", endpoint: hub.Endpoint, token: hub.Token, client: &httpsOnly}, nil
	}
	return hubAccess{}, failf(CodeInputInvalid, false, "model source %q is not huggingface or beam-hub", hub.Source)
}

func (access hubAccess) refused(repo string, status int) error {
	if access.source == "beam-hub" {
		return failf(CodeHFGated, false, "%s is private on the Beam Hub: the organization's key is needed (HTTP %d)", repo, status)
	}
	return failf(CodeHFGated, false, "%s is gated or private: a Hugging Face token is needed (HTTP %d)", repo, status)
}

func (hf *HuggingFace) lock(key string) func() {
	hf.locksMu.Lock()
	if hf.locks == nil {
		hf.locks = map[string]*sync.Mutex{}
	}
	lock := hf.locks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		hf.locks[key] = lock
	}
	hf.locksMu.Unlock()
	lock.Lock()
	return lock.Unlock
}

func NewHuggingFace(directory string) *HuggingFace {
	endpoint := strings.TrimSpace(os.Getenv(EnvHFEndpoint))
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("HF_ENDPOINT"))
	}
	if endpoint == "" {
		endpoint = "https://huggingface.co"
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = time.Minute
	return &HuggingFace{Directory: directory, Endpoint: strings.TrimRight(endpoint, "/"), Client: &http.Client{Transport: transport},
		Now: time.Now, IdleTimeout: 2 * time.Minute, HubOrigins: HubOriginsFrom(os.Getenv(EnvHubOrigins))}
}

func HubOriginsFrom(value string) []string {
	var origins []string
	for _, entry := range strings.Split(value, ",") {
		origin := strings.TrimRight(strings.ToLower(strings.TrimSpace(entry)), "/")
		if validHubOrigin(origin) && !contains(origins, origin) {
			origins = append(origins, origin)
		}
	}
	return origins
}

func (hf *HuggingFace) ModelDirectory(hub Hub, repo, revision string) string {
	source, endpoint := hub.Source, strings.TrimRight(hub.Endpoint, "/")
	if source == "" {
		source = "huggingface"
	}
	if endpoint == "" && source == "huggingface" {
		endpoint = hf.Endpoint
	}
	host := endpoint
	if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
		host = parsed.Host
	}
	host = strings.NewReplacer(":", "_", "/", "_", "\\", "_").Replace(strings.ToLower(host))
	if host == "" || host == "." || host == ".." {
		host = "_"
	}
	if source == "beam-hub" && hub.Token != "" {

		return filepath.Join(hf.Directory, source, host, "private", strings.ReplaceAll(repo, "/", "--"), revision)
	}
	return filepath.Join(hf.Directory, source, host, strings.ReplaceAll(repo, "/", "--"), revision)
}

func (hf *HuggingFace) Download(ctx context.Context, hub Hub, repo, revision string, files []ModelFile, progress Progress) (string, error) {
	if !repoPattern.MatchString(repo) || !revisionPattern.MatchString(revision) {
		return "", failf(CodeInputInvalid, false, "model repo or revision is invalid")
	}
	access, err := hf.access(hub)
	if err != nil {
		return "", err
	}
	var total, done int64
	for _, file := range files {
		if !safeRelativePath(file.Path) {
			return "", failf(CodeInputInvalid, false, "model file %q is invalid", file.Path)
		}
		if access.source == "beam-hub" && !sha256Pattern.MatchString(file.SHA256) {
			return "", failf(CodeInputInvalid, false, "Beam Hub file %q has no sha256", file.Path)
		}
		total += file.Size
	}
	directory := hf.ModelDirectory(hub, repo, revision)
	unlock := hf.lock(directory)
	defer unlock()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", failf(CodeHFDownloadFailed, true, "create the model directory: %v", err)
	}
	if free, err := freeBytes(directory); err == nil && total > 0 {
		missing := int64(0)
		for _, file := range files {
			if info, err := os.Stat(filepath.Join(directory, filepath.FromSlash(file.Path))); err != nil || info.Size() != file.Size {
				missing += file.Size
			}
		}
		if missing+(2<<30) > free {
			return "", failf(CodeCapacity, false, "the model needs %d MiB more disk, %d MiB free", missing>>20, free>>20)
		}
	}
	now := hf.Now
	if now == nil {
		now = time.Now
	}
	lastReport := time.Time{}
	report := func(force bool) {
		if progress == nil {
			return
		}
		if t := now(); force || t.Sub(lastReport) >= time.Second {
			lastReport = t
			progress(map[string]any{"phase": "download", "bytes": done, "totalBytes": total, "message": repo})
		}
	}
	report(true)
	for _, file := range files {
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		if hf.complete(target, file) {
			done += file.Size
			report(false)
			continue
		}
		base := done
		if err := hf.downloadFile(ctx, access, repo, revision, file, target, func(written int64) { done = base + written; report(false) }); err != nil {
			return "", err
		}
		done = base + file.Size
	}
	report(true)
	return directory, nil
}

func (hf *HuggingFace) complete(target string, file ModelFile) bool {
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() || (file.Size > 0 && info.Size() != file.Size) {
		return false
	}
	if file.SHA256 == "" {
		return true
	}
	marker, err := os.ReadFile(target + ".sha256")
	return err == nil && strings.TrimSpace(string(marker)) == file.SHA256
}

func (hf *HuggingFace) downloadFile(ctx context.Context, access hubAccess, repo, revision string, file ModelFile, target string, written func(int64)) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return failf(CodeHFDownloadFailed, true, "create %s: %v", filepath.Dir(target), err)
	}
	partial := target + ".partial"
	var hasher hash.Hash
	if file.SHA256 != "" {
		hasher = sha256.New()
	}
	offset := int64(0)
	if info, err := os.Stat(partial); err == nil && info.Mode().IsRegular() && (file.Size == 0 || info.Size() < file.Size) {
		offset = info.Size()
		if hasher != nil && offset > 0 {
			existing, err := os.Open(partial)
			if err != nil {
				offset = 0
			} else {
				if _, err := io.Copy(hasher, existing); err != nil {
					offset = 0
					hasher.Reset()
				}
				existing.Close()
			}
		}
	} else {
		_ = os.Remove(partial)
	}
	escaped := make([]string, 0)
	for _, part := range strings.Split(file.Path, "/") {
		escaped = append(escaped, url.PathEscape(part))
	}
	address := fmt.Sprintf("%s/%s/resolve/%s/%s", access.endpoint, repo, revision, strings.Join(escaped, "/"))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := hf.IdleTimeout
	if idle <= 0 {
		idle = 2 * time.Minute
	}
	stall := time.AfterFunc(idle, cancel)
	defer stall.Stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return failf(CodeHFDownloadFailed, false, "invalid download URL for %s", file.Path)
	}
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	if access.token != "" {

		request.Header.Set("Authorization", "Bearer "+access.token)
	}
	request.Header.Set("User-Agent", "beam-agent")
	response, err := access.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return failf(CodeHFDownloadFailed, true, "download %s: %v", file.Path, redactURL(err))
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return access.refused(repo, response.StatusCode)
	case response.StatusCode == http.StatusOK:
		if offset > 0 {

			offset = 0
			if hasher != nil {
				hasher.Reset()
			}
		}
	case response.StatusCode == http.StatusPartialContent && offset > 0:
		if start, ok := contentRangeStart(response.Header.Get("Content-Range")); !ok || start != offset {
			_ = os.Remove(partial)
			return failf(CodeHFDownloadFailed, true, "download %s: the server resumed at another offset, retry", file.Path)
		}
	case response.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		_ = os.Remove(partial)
		return failf(CodeHFDownloadFailed, true, "download %s: the partial file is stale, retry", file.Path)
	default:
		return failf(CodeHFDownloadFailed, response.StatusCode >= 500, "download %s: HTTP %d", file.Path, response.StatusCode)
	}
	flags := os.O_WRONLY | os.O_CREATE
	if offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	out, err := os.OpenFile(partial, flags, 0o600)
	if err != nil {
		return failf(CodeHFDownloadFailed, true, "open %s: %v", partial, err)
	}
	writers := []io.Writer{out}
	if hasher != nil {
		writers = append(writers, hasher)
	}
	counter := &countingWriter{count: offset, report: func(count int64) { stall.Reset(idle); written(count) }}
	writers = append(writers, counter)
	limit := int64(1 << 50)
	if file.Size > 0 {
		limit = file.Size - offset + 1
	}
	_, copyErr := io.Copy(io.MultiWriter(writers...), io.LimitReader(response.Body, limit))
	closeErr := out.Close()
	if copyErr != nil {
		return failf(CodeHFDownloadFailed, true, "download %s was cut short (stalled or interrupted): %v", file.Path, redactURL(copyErr))
	}
	if closeErr != nil {
		return failf(CodeHFDownloadFailed, true, "write %s: %v", partial, closeErr)
	}
	if file.Size > 0 && counter.count != file.Size {
		if counter.count > file.Size {
			_ = os.Remove(partial)
		}
		return failf(CodeHFDownloadFailed, true, "download %s: %d bytes, expected %d", file.Path, counter.count, file.Size)
	}
	sum := ""
	if hasher != nil {
		sum = hex.EncodeToString(hasher.Sum(nil))
		if sum != file.SHA256 {
			_ = os.Remove(partial)
			return failf(CodeHFDownloadFailed, true, "download %s does not match its sha256", file.Path)
		}
	}
	if err := os.Rename(partial, target); err != nil {
		return failf(CodeHFDownloadFailed, true, "keep %s: %v", file.Path, err)
	}
	if sum != "" {
		_ = os.WriteFile(target+".sha256", []byte(sum+"\n"), 0o600)
	}
	return nil
}

type countingWriter struct {
	count  int64
	report func(int64)
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	writer.count += int64(len(data))
	if writer.report != nil {
		writer.report(writer.count)
	}
	return len(data), nil
}

func redactURL(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err.Error()
	}
	return err.Error()
}

func contentRangeStart(value string) (int64, bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(value), "bytes ")
	if !found {
		return 0, false
	}
	first, _, found := strings.Cut(rest, "-")
	if !found {
		return 0, false
	}
	start, err := strconv.ParseInt(first, 10, 64)
	return start, err == nil
}
