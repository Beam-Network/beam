package seat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Beam-Network/beam/internal/modelserve"
)

type serveStore struct {
	directory string

	quota int64

	mu sync.Mutex

	pending int64

	wrapUploadWriter func(io.Writer) io.Writer
}

const serveUploadDirectory = ".uploads"

var serveDatasetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func (*serveStore) FolderRoot(string) (string, error) { return "", modelserve.ErrDataNotFound }

func (store *serveStore) versionPath(dataset string, version int64) string {
	return filepath.Join(store.directory, dataset, "v"+strconv.FormatInt(version, 10))
}

func (store *serveStore) latest(dataset string) int64 {
	entries, _ := os.ReadDir(filepath.Join(store.directory, dataset))
	latest := int64(0)
	for _, entry := range entries {
		name, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || !strings.HasPrefix(name, "v") {
			continue
		}
		if version, err := strconv.ParseInt(name[1:], 10, 64); err == nil && version > latest {
			latest = version
		}
	}
	return latest
}

func (store *serveStore) next(dataset string) int64 {
	directory := filepath.Join(store.directory, dataset)
	entries, _ := os.ReadDir(directory)
	records := map[string]bool{}
	for _, entry := range entries {
		if name, found := strings.CutSuffix(entry.Name(), ".json"); found {
			records[name] = true
		}
	}
	latest := int64(0)
	for _, entry := range entries {
		name, record := strings.CutSuffix(entry.Name(), ".json")
		if !strings.HasPrefix(name, "v") || (!record && strings.Contains(name, ".")) {
			continue
		}
		version, err := strconv.ParseInt(name[1:], 10, 64)
		if err != nil {
			continue
		}
		if !record && !records[name] {
			path := filepath.Join(directory, name)
			_ = os.Remove(path + ".json.tmp")
			if err := os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		latest = max(latest, version)
	}
	return latest + 1
}

func (store *serveStore) OpenDataset(dataset string, version int64) (*os.File, modelserve.DatasetVersion, error) {
	if !serveDatasetName.MatchString(dataset) || version < 0 {
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if version == 0 {
		version = store.latest(dataset)
	}
	encoded, err := os.ReadFile(store.versionPath(dataset, version) + ".json")
	if err != nil {
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	var record modelserve.DatasetVersion
	if err := json.Unmarshal(encoded, &record); err != nil {
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	path := store.versionPath(dataset, version)
	checked, err := os.Lstat(path)
	if err != nil || !checked.Mode().IsRegular() {
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	if opened, err := file.Stat(); err != nil || !os.SameFile(checked, opened) {
		file.Close()
		return nil, modelserve.DatasetVersion{}, modelserve.ErrDataNotFound
	}
	return file, record, nil
}

func (store *serveStore) KeepDataset(ctx context.Context, file string, version modelserve.DatasetVersion, _, _ string) (modelserve.DatasetVersion, error) {
	if !serveDatasetName.MatchString(version.Dataset) {
		return modelserve.DatasetVersion{}, errors.New("invalid dataset name")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.quota > 0 && store.used()+store.pending+version.SizeBytes > store.quota {
		return modelserve.DatasetVersion{}, modelserve.ErrStoreFull
	}
	version.Version = store.next(version.Dataset)

	version.Confidential = false
	target := store.versionPath(version.Dataset, version.Version)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return modelserve.DatasetVersion{}, err
	}
	input, err := os.Open(file)
	if err != nil {
		return modelserve.DatasetVersion{}, err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return modelserve.DatasetVersion{}, err
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(output, hash), io.LimitReader(contextReader{ctx: ctx, reader: input}, version.SizeBytes+1))
	if err := errors.Join(copyErr, output.Close()); err != nil || written != version.SizeBytes ||
		hex.EncodeToString(hash.Sum(nil)) != version.SHA256 {
		_ = os.Remove(target)
		if err == nil {
			err = errors.New("the job's output changed while it was kept")
		}
		return modelserve.DatasetVersion{}, err
	}
	encoded, _ := json.Marshal(version)
	if err := writeAtomicJSONBytes(target+".json", encoded); err != nil {
		_ = os.Remove(target)
		return modelserve.DatasetVersion{}, err
	}
	return version, nil
}

func (store *serveStore) used() int64 {
	total := int64(0)
	_ = filepath.WalkDir(store.directory, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() && path == filepath.Join(store.directory, serveUploadDirectory) {
			return filepath.SkipDir
		}
		if err == nil && entry.Type().IsRegular() && !strings.HasSuffix(entry.Name(), ".json") && !strings.HasSuffix(entry.Name(), ".tmp") {
			if _, recordErr := os.Lstat(path + ".json"); recordErr != nil {
				return nil
			}
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func writeAtomicJSONBytes(path string, data []byte) error {
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}
