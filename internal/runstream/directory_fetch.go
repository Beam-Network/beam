package runstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
)

const MaxDirectoryBytes = 33_554_432

const DirectoryMediaType = "application/vnd.beam.run-directory.v1+json"

type DirectoryRef struct {
	SHA256    string
	SizeBytes int64
	URL       string
}

type DirectoryFetch struct {
	Bytes    []byte
	Fetched  bool
	Duration time.Duration
	Attempts int
}

var ErrDirectoryMismatch = errors.New("runstream: the fetched directory is not the one named")

type DirectoryFetcherConfig struct {
	Client   *http.Client
	Timeout  time.Duration
	Attempts int
	Backoff  time.Duration
	Keep     int
}

type DirectoryFetcher struct {
	config  DirectoryFetcherConfig
	mu      sync.Mutex
	entries map[string]*directoryEntry
	order   []string
}

type directoryEntry struct {
	done  chan struct{}
	fetch DirectoryFetch
	err   error
}

var directoryDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func NewDirectoryFetcher(config DirectoryFetcherConfig) *DirectoryFetcher {
	if config.Client == nil {
		config.Client = http.DefaultClient
	}
	if config.Timeout <= 0 {
		config.Timeout = 30 * time.Second
	}
	if config.Attempts <= 0 {
		config.Attempts = 6
	}
	if config.Backoff <= 0 {
		config.Backoff = 500 * time.Millisecond
	}
	if config.Keep <= 0 {
		config.Keep = 8
	}
	return &DirectoryFetcher{config: config, entries: map[string]*directoryEntry{}}
}

func (f *DirectoryFetcher) Fetch(ctx context.Context, ref DirectoryRef) (DirectoryFetch, error) {
	if !directoryDigest.MatchString(ref.SHA256) || ref.SizeBytes < 1 || ref.SizeBytes > MaxDirectoryBytes || ref.URL == "" {
		return DirectoryFetch{}, fmt.Errorf("runstream: a directory ref of a digest, 1..%d bytes and a URL", MaxDirectoryBytes)
	}
	f.mu.Lock()
	entry, found := f.entries[ref.SHA256]
	if !found {
		entry = &directoryEntry{done: make(chan struct{})}
		f.entries[ref.SHA256] = entry
		f.order = append(f.order, ref.SHA256)
		for len(f.order) > f.config.Keep {
			delete(f.entries, f.order[0])
			f.order = f.order[1:]
		}
	}
	f.mu.Unlock()
	if !found {
		go f.run(ref, entry)
	}
	select {
	case <-entry.done:
	case <-ctx.Done():
		return DirectoryFetch{}, ctx.Err()
	}
	if entry.err != nil {
		return DirectoryFetch{}, entry.err
	}
	fetch := entry.fetch
	fetch.Fetched = !found
	return fetch, nil
}

func (f *DirectoryFetcher) run(ref DirectoryRef, entry *directoryEntry) {
	started := time.Now()
	data, attempts, err := f.get(ref)
	entry.fetch = DirectoryFetch{Bytes: data, Duration: time.Since(started), Attempts: attempts}
	entry.err = err
	if err != nil {
		f.mu.Lock()
		if f.entries[ref.SHA256] == entry {
			delete(f.entries, ref.SHA256)
			for index, digest := range f.order {
				if digest == ref.SHA256 {
					f.order = append(f.order[:index], f.order[index+1:]...)
					break
				}
			}
		}
		f.mu.Unlock()
	}
	close(entry.done)
}

type directoryFault struct {
	err   error
	final bool
}

func (f *DirectoryFetcher) get(ref DirectoryRef) ([]byte, int, error) {
	delay := f.config.Backoff
	var last error
	for attempt := 1; attempt <= f.config.Attempts; attempt++ {
		data, fault := f.attempt(ref)
		if fault == nil {
			return data, attempt, nil
		}
		last = fault.err
		if fault.final || attempt == f.config.Attempts {
			return nil, attempt, last
		}
		time.Sleep(delay)
		delay *= 2
	}
	return nil, f.config.Attempts, last
}

func (f *DirectoryFetcher) attempt(ref DirectoryRef) ([]byte, *directoryFault) {
	ctx, cancel := context.WithTimeout(context.Background(), f.config.Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.URL, nil)
	if err != nil {
		return nil, &directoryFault{err: errors.New("runstream: the directory URL does not parse"), final: true}
	}
	request.Header.Set("Accept", DirectoryMediaType)
	response, err := f.config.Client.Do(request)
	if err != nil {

		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return nil, &directoryFault{err: fmt.Errorf("runstream: fetch the directory from %s://%s%s: %w", request.URL.Scheme, request.URL.Host, request.URL.Path, err)}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusOK:
	case response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests:
		return nil, &directoryFault{err: fmt.Errorf("runstream: fetch the directory: HTTP %d", response.StatusCode)}
	default:
		return nil, &directoryFault{err: fmt.Errorf("runstream: fetch the directory: HTTP %d", response.StatusCode), final: true}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, ref.SizeBytes+1))
	if err != nil {
		return nil, &directoryFault{err: fmt.Errorf("runstream: read the directory: %w", err)}
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != ref.SizeBytes || hex.EncodeToString(sum[:]) != ref.SHA256 {
		return nil, &directoryFault{err: fmt.Errorf("%w: %d bytes, SHA-256 %s; named %d bytes, %s", ErrDirectoryMismatch, len(data), hex.EncodeToString(sum[:]), ref.SizeBytes, ref.SHA256), final: true}
	}
	return data, nil
}
