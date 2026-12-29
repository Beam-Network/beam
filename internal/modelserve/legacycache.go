package modelserve

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

const legacyCacheMarker = ".beam-legacy-cache-removed"

var legacyRepoFolderPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}--[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

func RemoveLegacyModelCache(directory string) ([]string, error) {
	info, err := os.Lstat(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	if _, err := os.Lstat(filepath.Join(directory, legacyCacheMarker)); err == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	var removed []string
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !legacyRepoFolderPattern.MatchString(entry.Name()) {
			continue
		}
		folder := filepath.Join(directory, entry.Name())
		if !legacyRevisionsOnly(folder) {
			continue
		}
		if err := os.RemoveAll(folder); err != nil {
			failures = append(failures, err)
			continue
		}
		removed = append(removed, entry.Name())
	}
	if len(failures) > 0 {
		return removed, errors.Join(failures...)
	}
	return removed, os.WriteFile(filepath.Join(directory, legacyCacheMarker), nil, 0o600)
}

func legacyRevisionsOnly(folder string) bool {
	if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || !revisionPattern.MatchString(entry.Name()) {
			return false
		}
	}
	return true
}

func (m *Manager) removeLegacyCache() {
	removed, err := RemoveLegacyModelCache(filepath.Join(m.models, "huggingface"))
	if len(removed) > 0 {
		m.logf("modelserve: removed %d model folders of the old cache layout under %s", len(removed), filepath.Join(m.models, "huggingface"))
	}
	if err != nil {
		m.logf("modelserve: old model cache cleanup: %v", err)
	}
}
