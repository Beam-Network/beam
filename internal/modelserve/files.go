package modelserve

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	rpcDir = "rpc"
	outDir = "out"
)

const maxInlineFileBytes = (MaxInlineFieldBytes - 1024) / 4 * 3

const maxCallFileRefBytes int64 = 64 << 20

func callFileRefLimit(spec *FileSpec) int64 {
	if spec.MaxBytes != nil && *spec.MaxBytes < maxCallFileRefBytes {
		return *spec.MaxBytes
	}
	return maxCallFileRefBytes
}

var fileExtensionPattern = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)

func fileLimit(spec *FileSpec) int64 {
	limit := int64(maxInlineFileBytes)
	if spec.MaxBytes != nil && *spec.MaxBytes < limit {
		limit = *spec.MaxBytes
	}
	return limit
}

func mediaTypeAllowed(allowed []string, mediaType string) bool {
	for _, candidate := range allowed {
		if candidate == mediaType {
			return true
		}
		if prefix, wildcard := strings.CutSuffix(candidate, "*"); wildcard && strings.HasPrefix(mediaType, prefix) {
			return true
		}
	}
	return false
}

type programFile struct {
	Path      string `json:"path"`
	MediaType string `json:"mediaType,omitempty"`
	Name      string `json:"name,omitempty"`
}

func fileSites(schema json.RawMessage) ([]SchemaField, error) {
	fields, err := SchemaFields(schema)
	if err != nil {
		return nil, err
	}
	sites := []SchemaField{}
	own := map[string]bool{}
	for _, field := range fields {
		if field.File != nil && field.Field != "" && !field.Item {
			own[field.Field] = true
			sites = append(sites, field)
		}
	}
	for _, field := range fields {
		if field.File != nil && field.Field != "" && field.Item && !own[field.Field] {
			sites = append(sites, field)
		}
	}
	return sites, nil
}

type callFiles struct {
	ctx       context.Context
	work      string
	requestID string

	data    AgentData
	written []string

	sharedOut bool

	own func(paths ...string) error

	uploads map[string]uploadTarget
	client  *http.Client
}

func newCallFiles(ctx context.Context, work, requestID string, data AgentData, sharedOut bool) (*callFiles, error) {
	if info, err := os.Lstat(filepath.Join(work, rpcDir)); err != nil || !info.IsDir() {
		return nil, failf(CodeProgramFailed, true, "the service's rpc folder is missing or not a folder")
	}
	files := &callFiles{ctx: ctx, work: work, requestID: requestID, data: data, sharedOut: sharedOut}
	if sharedOut {
		return files, nil
	}
	if err := files.resetOut(); err != nil {
		return nil, err
	}
	return files, nil
}

func (files *callFiles) resetOut() error {
	out := filepath.Join(files.work, outDir)
	if err := os.RemoveAll(out); err != nil {
		return failf(CodeProgramFailed, true, "empty the out folder: %v", err)
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return failf(CodeProgramFailed, true, "create the out folder: %v", err)
	}
	if files.own != nil {
		if err := files.own(out); err != nil {
			return failf(CodeProgramFailed, true, "hand the out folder to the container user: %v", err)
		}
	}
	return nil
}

func (files *callFiles) ownWritten() error {
	if files.own == nil {
		return nil
	}
	for _, name := range files.written {
		if err := files.own(filepath.Join(files.work, rpcDir, name)); err != nil {
			return failf(CodeProgramFailed, true, "hand an input file to the container user: %v", err)
		}
	}
	return nil
}

func (files *callFiles) cleanup() {
	for _, name := range files.written {
		_ = os.Remove(filepath.Join(files.work, rpcDir, name))
	}
	if !files.sharedOut {
		_ = files.resetOut()
	}
}

func (files *callFiles) materialize(schema json.RawMessage, input map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	object, err := schemaObject(schema)
	if err != nil {
		return nil, invalidf("the operation's input schema: %v", err)
	}
	if required, ok := object["required"].([]any); ok {
		for _, entry := range required {
			if name, ok := entry.(string); ok {
				if _, present := input[name]; !present {
					return nil, invalidf("input field %s is required", name)
				}
			}
		}
	}
	sites, err := fileSites(schema)
	if err != nil {
		return nil, invalidf("the operation's input schema: %v", err)
	}
	copied := maps.Clone(input)
	for _, site := range sites {
		raw, present := input[site.Field]
		if !present {
			continue
		}
		if !site.Item {
			value, err := files.write(site, -1, raw)
			if err != nil {
				return nil, err
			}
			copied[site.Field] = value
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil || items == nil {
			return nil, invalidf("input field %s is an array of files", site.Field)
		}
		values := make([]json.RawMessage, 0, len(items))
		for index, item := range items {
			value, err := files.write(site, index, item)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		copied[site.Field], _ = json.Marshal(values)
	}
	return copied, nil
}

func (files *callFiles) write(site SchemaField, index int, raw json.RawMessage) (json.RawMessage, error) {
	label := site.Field
	if index >= 0 {
		label += "[" + strconv.Itoa(index) + "]"
	}
	if fileKind(raw) == "url" {
		return files.download(site, index, label, raw)
	}
	ref, err := ParseFileRef(raw)
	if err != nil {
		return nil, invalidf("input field %s: %v", label, err)
	}
	if ref.Kind != "inline" {
		return files.copyRef(site, index, label, ref)
	}
	if !mediaTypeAllowed(site.File.MediaTypes, ref.MediaType) {
		return nil, invalidf("input field %s: media type %s is not one of %s", label, ref.MediaType, strings.Join(site.File.MediaTypes, ", "))
	}
	data, err := base64.StdEncoding.DecodeString(ref.Data)
	if err != nil {
		return nil, invalidf("input field %s: data is not base64", label)
	}
	if limit := fileLimit(site.File); int64(len(data)) > limit {
		return nil, invalidf("input field %s: the file exceeds %d bytes", label, limit)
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
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return nil, failf(CodeProgramFailed, true, "write input field %s: %v", label, err)
	}
	return json.Marshal(programFile{Path: rpcDir + "/" + name, MediaType: ref.MediaType, Name: ref.Name})
}

func (files *callFiles) inputName(site SchemaField, index int, fileName string) string {
	name := files.requestID + "-" + site.Field
	if index >= 0 {
		name += "-" + strconv.Itoa(index)
	}
	if extension := strings.ToLower(path.Ext(fileName)); fileExtensionPattern.MatchString(extension) {
		name += extension
	}
	return name
}

func (files *callFiles) copyRef(site SchemaField, index int, label string, ref FileRef) (json.RawMessage, error) {
	file, err := openDataFile(files.data, ref, site.File, callFileRefLimit(site.File), "input field "+label)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	name := files.inputName(site, index, file.name)
	root, err := os.OpenRoot(filepath.Join(files.work, rpcDir))
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "open the rpc folder: %v", err)
	}
	defer root.Close()
	files.written = append(files.written, name)
	if err := copyDataFile(files.ctx, file, root, name); err != nil {
		return nil, failf(CodeProgramFailed, true, "copy input field %s: %v", label, err)
	}
	return json.Marshal(programFile{Path: rpcDir + "/" + name, MediaType: file.mediaType, Name: file.name})
}

func (files *callFiles) collect(schema json.RawMessage, output map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	sites, err := fileSites(schema)
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "the operation's output schema: %v", err)
	}
	copied := maps.Clone(output)
	var uploads []*pendingUpload
	defer func() {
		for _, upload := range uploads {
			_ = upload.file.Close()
		}
	}()
	for _, site := range sites {
		raw, present := output[site.Field]
		if !present {
			continue
		}
		if target, ok := files.uploads[site.Field]; ok && !site.Item {
			upload, err := files.prepareUpload(site, raw, target)
			if err != nil {
				return nil, err
			}
			uploads = append(uploads, upload)
			continue
		}
		if !site.Item {
			value, err := files.read(site, -1, raw)
			if err != nil {
				return nil, err
			}
			copied[site.Field] = value
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil || items == nil {
			return nil, failf(CodeProgramFailed, false, "output field %s is an array of files", site.Field)
		}
		values := make([]json.RawMessage, 0, len(items))
		for index, item := range items {
			value, err := files.read(site, index, item)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		copied[site.Field], _ = json.Marshal(values)
	}
	if len(uploads) > 0 {
		values, err := files.uploadAll(uploads)
		if err != nil {
			return nil, err
		}
		maps.Copy(copied, values)
	}
	return copied, nil
}

type checkedOutput struct {
	field, label, mediaType, name string
	file                          *os.File
	size                          int64
}

func (files *callFiles) openOutput(site SchemaField, index int, raw json.RawMessage, limit int64) (*checkedOutput, error) {
	label := site.Field
	if index >= 0 {
		label += "[" + strconv.Itoa(index) + "]"
	}
	var value programFile
	if err := decodeStrict(raw, &value); err != nil {
		return nil, failf(CodeProgramFailed, false, "output field %s is a file {path, mediaType?, name?}: %v", label, err)
	}
	relative, under := strings.CutPrefix(value.Path, outDir+"/")
	if !under || !safeRelativePath(relative) {
		return nil, failf(CodeProgramFailed, false, "output field %s: %q is not a safe path under %s/", label, value.Path, outDir)
	}
	mediaType := value.MediaType
	if mediaType == "" && len(site.File.MediaTypes) == 1 && !strings.HasSuffix(site.File.MediaTypes[0], "/*") {
		mediaType = site.File.MediaTypes[0]
	}
	if !mediaTypePattern.MatchString(mediaType) || !mediaTypeAllowed(site.File.MediaTypes, mediaType) {
		return nil, failf(CodeProgramFailed, false, "output field %s: media type %q is not one of %s", label, mediaType, strings.Join(site.File.MediaTypes, ", "))
	}
	name := value.Name
	if name == "" {
		name = path.Base(relative)
	}
	if !safeRelativePathWithin(name, 255) || strings.Contains(name, "/") {
		return nil, failf(CodeProgramFailed, false, "output field %s: name %q is not a file name", label, name)
	}
	root, err := os.OpenRoot(filepath.Join(files.work, outDir))
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "open the out folder: %v", err)
	}
	defer root.Close()
	info, err := root.Lstat(relative)
	if err != nil || !info.Mode().IsRegular() {
		return nil, failf(CodeProgramFailed, false, "output field %s: %s is not a file the program wrote", label, value.Path)
	}
	if info.Size() > limit {
		return nil, failf(CodeProgramFailed, false, "output field %s: the file exceeds %d bytes", label, limit)
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "output field %s: %v", label, err)
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() > limit {
		_ = file.Close()
		return nil, failf(CodeProgramFailed, false, "output field %s: the file cannot be read within %d bytes", label, limit)
	}
	return &checkedOutput{field: site.Field, label: label, mediaType: mediaType, name: name, file: file, size: opened.Size()}, nil
}

func (files *callFiles) read(site SchemaField, index int, raw json.RawMessage) (json.RawMessage, error) {
	limit := fileLimit(site.File)
	output, err := files.openOutput(site, index, raw, limit)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(output.file, limit+1))
	_ = output.file.Close()
	if err != nil || int64(len(data)) > limit {
		return nil, failf(CodeProgramFailed, false, "output field %s: the file cannot be read within %d bytes", output.label, limit)
	}
	encoded, _ := json.Marshal(map[string]string{"kind": "inline", "mediaType": output.mediaType, "data": base64.StdEncoding.EncodeToString(data), "name": output.name})
	if _, err := ParseFileRef(encoded); err != nil {
		return nil, failf(CodeProgramFailed, false, "output field %s: %v", output.label, err)
	}
	return encoded, nil
}
