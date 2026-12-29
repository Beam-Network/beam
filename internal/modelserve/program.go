package modelserve

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

const maxProgramBytes = 64 << 20

type programCache struct {
	directory string
	client    *http.Client

	fetch func(ctx context.Context, program Program) ([]byte, error)
	mu    sync.Mutex
}

func (cache *programCache) ensure(ctx context.Context, program Program) (string, error) {
	sha := program.ArtifactSHA256
	target := filepath.Join(cache.directory, "sha256", sha)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if info, err := os.Stat(filepath.Join(target, ".complete")); err == nil && info.Mode().IsRegular() {
		return target, nil
	}
	archive, err := cache.download(ctx, program)
	if err != nil {
		return "", err
	}
	staging := target + ".tmp"
	_ = makeWritable(staging)
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return "", err
	}
	if err := extractArchive(archive, staging); err != nil {
		_ = os.RemoveAll(staging)
		return "", failf(CodeProgramFailed, false, "%s@%s: %v", program.Package, program.Version, err)
	}
	if err := checkManifest(staging, program); err != nil {
		_ = os.RemoveAll(staging)
		return "", failf(CodeProgramFailed, false, "%s@%s: %v", program.Package, program.Version, err)
	}
	if err := os.WriteFile(filepath.Join(staging, ".complete"), []byte(sha+"\n"), 0o400); err != nil {
		return "", err
	}
	_ = makeWritable(target)
	_ = os.RemoveAll(target)
	if err := os.Rename(staging, target); err != nil {
		return "", err
	}
	if err := makeReadOnly(target); err != nil {
		return "", err
	}
	return target, nil
}

func (cache *programCache) download(ctx context.Context, program Program) ([]byte, error) {
	if cache.fetch != nil {
		data, err := cache.fetch(ctx, program)
		if err != nil {
			return nil, failf(CodeProgramFailed, true, "%s@%s: the program's archive is unavailable on this host: %v", program.Package, program.Version, err)
		}
		return checkedArchive(program, data)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, program.ArtifactURL, nil)
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "%s@%s: the artifact URL is invalid", program.Package, program.Version)
	}
	request.Header.Set("Cache-Control", "no-store")
	response, err := cache.client.Do(request)
	if err != nil {

		return nil, failf(CodeProgramFailed, true, "%s@%s: the artifact URL cannot be reached (%s)", program.Package, program.Version, redactURL(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, failf(CodeProgramFailed, true, "%s@%s: the artifact URL answered HTTP %d", program.Package, program.Version, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxProgramBytes+1))
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "%s@%s: the download was cut short", program.Package, program.Version)
	}
	return checkedArchive(program, data)
}

func checkedArchive(program Program, data []byte) ([]byte, error) {
	if len(data) > maxProgramBytes {
		return nil, failf(CodeProgramFailed, false, "%s@%s: the archive exceeds %d bytes", program.Package, program.Version, maxProgramBytes)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != program.ArtifactSHA256 {
		return nil, failf(CodeProgramFailed, false, "%s@%s: the archive does not match artifactSha256", program.Package, program.Version)
	}
	return data, nil
}

func extractArchive(archive []byte, directory string) error {
	entries, err := readArchive(archive)
	if err != nil {
		return err
	}
	prefix := commonTopFolder(entries)
	written := int64(0)
	for _, entry := range entries {
		name := strings.TrimPrefix(entry.name, prefix)
		if name == "" {
			continue
		}
		target := filepath.Join(directory, filepath.FromSlash(name))
		if entry.dir {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}
		written += int64(len(entry.data))
		if written > 4*maxProgramBytes {
			return errors.New("the archive expands beyond its limit")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if entry.mode&0o111 != 0 {
			mode = 0o700
		}
		if err := os.WriteFile(target, entry.data, mode); err != nil {
			return err
		}
	}
	return nil
}

type archiveEntry struct {
	name string
	dir  bool
	mode int64
	data []byte
}

func readArchive(archive []byte) ([]archiveEntry, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("the archive is not gzip: %w", err)
	}
	reader := tar.NewReader(compressed)
	entries := []archiveEntry{}
	total := int64(0)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the archive: %w", err)
		}
		name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(header.Name, "\\", "/")), "./")
		if name == "." {
			continue
		}
		if !safeRelativePath(name) {
			return nil, fmt.Errorf("the archive has an unsafe path %q", header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			entries = append(entries, archiveEntry{name: name, dir: true})
		case tar.TypeReg:
			total += header.Size
			if total > 4*maxProgramBytes {
				return nil, errors.New("the archive expands beyond its limit")
			}
			data, err := io.ReadAll(io.LimitReader(reader, header.Size))
			if err != nil {
				return nil, err
			}
			entries = append(entries, archiveEntry{name: name, mode: header.Mode, data: data})
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
		default:
			return nil, fmt.Errorf("the archive has a link or special file %q", header.Name)
		}
	}
}

func commonTopFolder(entries []archiveEntry) string {
	top := ""
	for _, entry := range entries {
		first, _, found := strings.Cut(entry.name, "/")
		if !found && !entry.dir {
			return ""
		}
		if top == "" {
			top = first
		} else if top != first {
			return ""
		}
	}
	if top == "" {
		return ""
	}
	return top + "/"
}

func checkManifest(directory string, program Program) error {
	raw, err := os.ReadFile(filepath.Join(directory, "beam-action.json"))
	if err != nil {
		return errors.New("the archive has no beam-action.json")
	}
	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("beam-action.json: %w", err)
	}
	if manifest.Name != program.Package || manifest.Version != program.Version {
		return fmt.Errorf("the archive is %s@%s", manifest.Name, manifest.Version)
	}
	return nil
}

func makeReadOnly(directory string) error {
	return filepath.Walk(directory, func(name string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		mode := os.FileMode(0o444)
		if info.Mode()&0o100 != 0 {
			mode = 0o555
		}
		return os.Chmod(name, mode)
	})
}

func makeWritable(directory string) error {
	return filepath.Walk(directory, func(name string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		return os.Chmod(name, info.Mode()|0o200)
	})
}
