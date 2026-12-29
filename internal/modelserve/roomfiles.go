package modelserve

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type RoomFiles interface {
	Open(ctx context.Context, object string) (RoomObject, error)

	Publish(ctx context.Context, file, key string) (string, error)
}

type RoomObject struct {
	Reader io.ReadCloser
	Size   int64

	Name string
}

const roomObjectsDir = "room-objects"

const roomObjectsKeep = 25 * time.Hour

func openRoomObject(ctx context.Context, files RoomFiles, ref FileRef, spec *FileSpec, limit int64, label string) (*dataFile, error) {
	if files == nil {
		return nil, failf(CodeModeUnavailable, false, "%s: room objects are read by the jobs of room sessions only", label)
	}
	object, err := files.Open(ctx, ref.Object)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrDataNotFound) {
			return nil, invalidf("%s: the room object %s did not reach this member", label, ref.Object)
		}
		return nil, failf(CodeProgramFailed, true, "%s: the room object %s cannot be read: %v", label, ref.Object, err)
	}
	name := ref.Name
	if name == "" {
		name = path.Base(strings.ReplaceAll(object.Name, "\\", "/"))
	}
	if !safeRelativePathWithin(name, 255) || strings.Contains(name, "/") {
		name = "input"
	}
	mediaType := ref.MediaType
	if mediaType == "" {
		mediaType = mediaTypeOfName(name)
	}
	if !mediaTypeAllowed(spec.MediaTypes, mediaType) {
		object.Reader.Close()
		return nil, invalidf("%s: media type %s is not one of %s", label, mediaType, strings.Join(spec.MediaTypes, ", "))
	}
	if object.Size > limit {
		object.Reader.Close()
		return nil, invalidf("%s: the file is %d bytes, over %d", label, object.Size, limit)
	}

	return &dataFile{reader: object.Reader, closer: object.Reader, size: object.Size, mediaType: mediaType, name: name}, nil
}

func (m *Manager) publishJobObjects(ctx context.Context, outRoot *os.Root, files RoomFiles, outputs []jobOutput, request JobRequest) (map[string]FileRef, error) {
	refs := map[string]FileRef{}
	if len(outputs) == 0 {
		return refs, nil
	}
	base := filepath.Join(m.state, roomObjectsDir)
	m.sweepRoomObjects(base)
	folder := filepath.Join(base, request.JobID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, failf(CodeProgramFailed, true, "stage the job's outputs: %v", err)
	}
	removeFolder := true
	defer func() {
		if removeFolder {
			os.RemoveAll(folder)
		}
	}()
	for _, output := range outputs {
		if output.size <= 0 {
			return nil, failf(CodeProgramFailed, false, "output %s: an empty file is not published as a room object", output.field)
		}
		name := output.field + extensionOf(output.mediaType)
		if extension := strings.ToLower(path.Ext(output.path)); fileExtensionPattern.MatchString(extension) {
			name = output.field + extension
		}
		target := filepath.Join(folder, name)
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, failf(CodeProgramFailed, true, "stage output %s: %v", output.field, err)
		}
		err = copyJobOutput(ctx, outRoot, output, file)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, codeOf(err, CodeProgramFailed)
		}
		object, err := files.Publish(ctx, target, "serve-job-"+request.JobID+"-"+output.field)
		if err != nil {
			if ctx.Err() != nil {

				removeFolder = false
				return nil, ctx.Err()
			}
			removeFolder = false
			return nil, failf(CodeProgramFailed, true, "publish output %s as a room object: %v", output.field, err)
		}
		m.logf("model service job %s published output %s as room object %s (%d bytes, %s)", request.JobID, output.field, object, output.size, output.mediaType)
		refs[output.field] = FileRef{Kind: "object", Object: object, MediaType: output.mediaType, Name: name}
	}
	return refs, nil
}

func (m *Manager) sweepRoomObjects(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	limit := m.now().Add(-roomObjectsKeep)
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && info.ModTime().Before(limit) {
			os.RemoveAll(filepath.Join(base, entry.Name()))
		}
	}
}
