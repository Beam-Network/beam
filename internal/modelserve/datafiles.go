package modelserve

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"mime"
	"os"
	"path"
	"strconv"
	"strings"
)

type DatasetVersion struct {
	Dataset      string
	Version      int64
	SHA256       string
	SizeBytes    int64
	MediaType    string
	Confidential bool
}

type AgentData interface {
	FolderRoot(folder string) (string, error)

	OpenDataset(dataset string, version int64) (*os.File, DatasetVersion, error)

	KeepDataset(ctx context.Context, file string, version DatasetVersion, jobID, operation string) (DatasetVersion, error)
}

var (
	ErrDataNotFound = errors.New("not found on this agent")
	ErrStoreFull    = errors.New("the dataset store is full")
)

const TarMediaType = "application/x-tar"

const maxDatasetTarEntries = 100_000

var extensionMediaTypes = map[string]string{
	".csv": "text/csv", ".tsv": "text/tab-separated-values", ".txt": "text/plain", ".md": "text/markdown",
	".json": "application/json", ".jsonl": "application/jsonl", ".ndjson": "application/x-ndjson",
	".parquet": "application/vnd.apache.parquet", ".arrow": "application/vnd.apache.arrow.file",
	".npy": "application/octet-stream", ".xml": "application/xml", ".yaml": "application/yaml", ".yml": "application/yaml",
	".html": "text/html", ".pdf": "application/pdf", ".zip": "application/zip", ".tar": TarMediaType, ".gz": "application/gzip",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif",
	".bmp": "image/bmp", ".tif": "image/tiff", ".tiff": "image/tiff",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".mkv": "video/x-matroska",
	".wav": "audio/wav", ".mp3": "audio/mpeg", ".flac": "audio/flac", ".ogg": "audio/ogg", ".m4a": "audio/mp4",
}

func mediaTypeOfName(name string) string {
	extension := strings.ToLower(path.Ext(name))
	if mediaType, known := extensionMediaTypes[extension]; known {
		return mediaType
	}
	if extension != "" {
		if mediaType, _, err := mime.ParseMediaType(mime.TypeByExtension(extension)); err == nil && mediaTypePattern.MatchString(mediaType) {
			return mediaType
		}
	}
	return "application/octet-stream"
}

func extensionOf(mediaType string) string {
	best := ""
	for extension, candidate := range extensionMediaTypes {
		if candidate == mediaType && (best == "" || len(extension) < len(best) || (len(extension) == len(best) && extension < best)) {
			best = extension
		}
	}
	return best
}

type dataFile struct {
	reader       io.Reader
	closer       io.Closer
	size         int64
	mediaType    string
	name         string
	confidential bool
}

func (file *dataFile) Close() error { return file.closer.Close() }

func openDataFile(data AgentData, ref FileRef, spec *FileSpec, limit int64, label string) (*dataFile, error) {
	if ref.Kind == "object" {
		return nil, failf(CodeModeUnavailable, false, "%s: room objects are read by the jobs of room sessions only", label)
	}
	if _, room := data.(roomScopeData); room {
		return nil, failf(CodeForbidden, false, "%s: a room session reads no folder or dataset of this machine", label)
	}
	if data == nil {
		return nil, failf(CodeModeUnavailable, false, "%s: this agent keeps no declared folders or dataset store", label)
	}
	var file *dataFile
	var err error
	switch ref.Kind {
	case "folder":
		file, err = openFolderFile(data, ref.Folder, ref.Path, label)
	case "dataset":
		version := int64(0)
		if ref.Version != nil {
			version = *ref.Version
		}
		file, err = openDatasetFile(data, ref.Dataset, version, ref.Path, label)
	default:
		return nil, invalidf("%s: a %s file is not read from the agent's data", label, ref.Kind)
	}
	if err != nil {
		return nil, err
	}
	if !mediaTypeAllowed(spec.MediaTypes, file.mediaType) {
		file.Close()
		return nil, invalidf("%s: media type %s is not one of %s", label, file.mediaType, strings.Join(spec.MediaTypes, ", "))
	}
	if file.size > limit {
		file.Close()
		return nil, invalidf("%s: the file is %d bytes, over %d", label, file.size, limit)
	}
	return file, nil
}

func openFolderFile(data AgentData, folder, relative, label string) (*dataFile, error) {
	root, err := data.FolderRoot(folder)
	if err != nil {
		return nil, invalidf("%s: the folder %s is not declared on this agent", label, folder)
	}
	folderRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, invalidf("%s: the folder %s cannot be read", label, folder)
	}
	defer folderRoot.Close()
	file, info, err := openRegularIn(folderRoot, relative)
	if err != nil {
		return nil, invalidf("%s: %s is not a regular file of the folder %s", label, relative, folder)
	}

	return &dataFile{reader: file, closer: file, size: info.Size(), mediaType: mediaTypeOfName(relative), name: path.Base(relative), confidential: true}, nil
}

func openRegularIn(root *os.Root, relative string) (*os.File, os.FileInfo, error) {
	if !safeRelativePath(relative) {
		return nil, nil, errors.New("not a safe relative path")
	}
	parts := strings.Split(relative, "/")
	for index := range parts[:len(parts)-1] {
		info, err := root.Lstat(strings.Join(parts[:index+1], "/"))
		if err != nil {
			return nil, nil, err
		}
		if !info.IsDir() {
			return nil, nil, errors.New("a part of the path is not a directory")
		}
	}
	checked, err := root.Lstat(relative)
	if err != nil {
		return nil, nil, err
	}
	if !checked.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(checked, opened) || !opened.Mode().IsRegular() {
		file.Close()
		return nil, nil, errors.New("the file changed while it was opened")
	}
	return file, opened, nil
}

func openDatasetFile(data AgentData, dataset string, version int64, member, label string) (*dataFile, error) {
	file, record, err := data.OpenDataset(dataset, version)
	if err != nil {
		if errors.Is(err, ErrDataNotFound) {
			if version == 0 {
				return nil, invalidf("%s: the dataset %s has no version on this agent", label, dataset)
			}
			return nil, invalidf("%s: %s v%d is not in this agent's store", label, dataset, version)
		}
		return nil, failf(CodeProgramFailed, true, "%s: the dataset store cannot be read", label)
	}
	name := dataset + "-v" + strconv.FormatInt(record.Version, 10)
	if member == "" {
		return &dataFile{reader: file, closer: file, size: record.SizeBytes, mediaType: record.MediaType, name: name + extensionOf(record.MediaType),
			confidential: record.Confidential}, nil
	}
	if record.MediaType != TarMediaType {
		file.Close()
		return nil, invalidf("%s: %s v%d is one %s file, not packed files a path can name", label, dataset, record.Version, record.MediaType)
	}
	reader, size, mediaType, err := DatasetMember(file, member)
	if err != nil {
		file.Close()
		return nil, invalidf("%s: %s v%d holds no regular file %s", label, dataset, record.Version, member)
	}
	return &dataFile{reader: reader, closer: file, size: size, mediaType: mediaType, name: path.Base(member),
		confidential: record.Confidential}, nil
}

func DatasetMember(packed io.Reader, member string) (io.Reader, int64, string, error) {
	reader := tar.NewReader(packed)
	for entries := 0; entries < maxDatasetTarEntries; entries++ {
		header, err := reader.Next()
		if err != nil {
			break
		}
		if strings.TrimPrefix(header.Name, "./") != member {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size < 0 {
			break
		}
		return reader, header.Size, mediaTypeOfName(member), nil
	}
	return nil, 0, "", ErrDataNotFound
}

func copyDataFile(ctx context.Context, file *dataFile, root *os.Root, name string) error {
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(out, io.LimitReader(contextReader{ctx: ctx, reader: file.reader}, file.size+1))
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if written != file.size {
		return errors.New("the file changed while it was copied")
	}
	return nil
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
