//go:build !linux

package seat

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

func walkScratch(root string, measure *scratchMeasure, _ func(id fileID) (int64, bool)) {
	type folder struct {
		path  string
		depth int
	}
	pending := []folder{{path: root}}
	for len(pending) > 0 && !measure.over() {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		info, err := os.Lstat(current.path)
		if err != nil || !info.IsDir() {
			continue
		}
		measure.charge(info.Size(), false, fileID{})
		if current.depth > scratchQuotaMaxDepth {
			measure.fail("the seat's folders are deeper than %d levels", scratchQuotaMaxDepth)
			return
		}
		entries, err := os.ReadDir(current.path)
		if errors.Is(err, fs.ErrPermission) {
			measure.fail("the Worker cannot open a folder of the seat: %v", err)
			return
		}
		for _, entry := range entries {
			path := filepath.Join(current.path, entry.Name())
			if entry.IsDir() {
				pending = append(pending, folder{path: path, depth: current.depth + 1})
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			measure.charge(info.Size(), false, fileID{})
		}
	}
}

func scratchFileID(os.FileInfo) (fileID, bool) { return fileID{}, false }
