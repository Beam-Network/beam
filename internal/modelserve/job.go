package modelserve

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxJobInputBytes int64 = 4 << 30

	maxJobOutputBytes int64 = 4 << 30

	maxJobDuration = time.Hour

	jobDiskMargin int64 = 512 << 20

	jobsDir = "jobs"
)

type runningJob struct {
	id        string
	operation string
	startedAt time.Time
	fraction  *float64
	done      *int64
	total     *int64
}

func (job *runningJob) status() map[string]any {
	entry := map[string]any{"jobId": job.id, "operation": job.operation, "startedAt": job.startedAt.UTC().Format(time.RFC3339)}
	if job.fraction != nil {
		entry["fraction"] = *job.fraction
	}
	if job.done != nil {
		entry["done"] = *job.done
	}
	if job.total != nil {
		entry["total"] = *job.total
	}
	return entry
}

func (m *Manager) Job(ctx context.Context, request JobRequest, auth Authorization, progress func(map[string]any)) (map[string]any, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	svc := m.services[request.ServiceID]
	switch {
	case svc == nil || svc.scope != auth.Scope || svc.state == "stopped" || svc.state == "failed" || svc.state == "stopping" || (svc.state == "ready" && svc.sessionEnded()):
		m.mu.Unlock()
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", request.ServiceID)
	case svc.state == "starting":
		m.mu.Unlock()
		return nil, failf(CodeBusy, true, "the service %s is still loading", request.ServiceID)
	case svc.request.Runtime == "host" && !auth.Host:
		m.mu.Unlock()
		return nil, failf(CodeForbidden, false, "this agent is not granted host.run")
	case svc.busy():
		m.mu.Unlock()
		return nil, failf(CodeBusy, true, "the service %s is running another request or job", request.ServiceID)
	}
	operation, declared := svc.request.Program.Predict.Operation(request.Operation)
	if !declared || !contains(svc.operations, request.Operation) {
		m.mu.Unlock()
		return nil, failf(CodeOperationUnknown, false, "the program serves no operation %q", request.Operation)
	}
	if operation.Mode != ModeJob {
		m.mu.Unlock()
		return nil, failf(CodeModeUnavailable, false, "operation %q is a %s operation, not job", request.Operation, operation.Mode)
	}
	if auth.Room() {

		if auth.Files == nil {
			m.mu.Unlock()
			return nil, failf(CodeModeUnavailable, false, "this member relays no room objects: a room session's job needs them")
		}
		if request.Output.Kind != "object" {
			m.mu.Unlock()
			return nil, invalidf("a room session's job writes room objects, never a dataset of this machine")
		}
	} else {
		if m.data == nil {
			m.mu.Unlock()
			return nil, failf(CodeModeUnavailable, false, "this agent keeps no dataset store: job operations need one")
		}
		if request.Output.Kind != "dataset" {
			m.mu.Unlock()
			return nil, failf(CodeModeUnavailable, false, "a job writes room objects in room sessions only; on this agent its output is a dataset")
		}
	}
	active := &activeRequest{id: request.JobID, cancel: make(chan struct{})}
	job := &runningJob{id: request.JobID, operation: request.Operation, startedAt: m.now()}

	svc.requests = map[string]*activeRequest{request.JobID: active}
	svc.job, svc.lastUsed = job, m.now()
	session, work, dir := svc.session, svc.work, svc.dir
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		svc.job = nil
		m.releaseSlotLocked(svc, request.JobID)
		m.mu.Unlock()
	}()

	inputSites, err := singleFileSites(operation.Input)
	if err != nil {
		return nil, invalidf("the operation's input schema: %v", err)
	}
	outputSites, err := singleFileSites(operation.Output)
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "the operation's output schema: %v", err)
	}
	if err := checkJobFields(operation.Input, inputSites, request); err != nil {
		return nil, err
	}

	workRoot, err := os.OpenRoot(work)
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "open the service's working folder: %v", err)
	}
	defer workRoot.Close()
	jobDir := jobsDir + "/" + request.JobID
	defer workRoot.RemoveAll(jobDir)

	staging := filepath.Join(dir, "staging-"+request.JobID)
	defer os.RemoveAll(staging)

	filesCtx, stopFiles := context.WithCancel(ctx)
	defer stopFiles()
	go func() {
		select {
		case <-active.cancel:
			stopFiles()
		case <-filesCtx.Done():
		}
	}()
	cancelled := func(err error) error {
		select {
		case <-active.cancel:
			return failf(CodeProgramFailed, false, "the job was cancelled")
		default:
			return err
		}
	}
	inputs, confidential, err := m.materializeJob(filesCtx, workRoot, jobDir, inputSites, request, auth)
	if err != nil {
		return nil, cancelled(err)
	}
	if svc.request.Runtime == "container" {

		if err := m.containerUser.handOver(filepath.Join(work, jobsDir), filepath.Join(work, jobDir)); err != nil {
			return nil, failf(CodeProgramFailed, true, "hand the job's folder to the container user: %v", err)
		}
	}

	started := m.now()
	relay := m.newJobProgressRelay(request.JobID, operation, confidential, progress)
	stopTicker := make(chan struct{})
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		ticker := time.NewTicker(relay.interval())
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				relay.flush(false)
			case <-stopTicker:
				return
			}
		}
	}()
	frame := JobFrame{JobID: request.JobID, Operation: request.Operation, Inputs: inputs, Parameters: request.Parameters,
		OutDir: jobDir + "/out"}
	result, err := session.job(ctx, frame, maxJobDuration, active.cancel, func(update *ProgressFrame) {
		m.mu.Lock()
		job.fraction, job.done, job.total = update.Fraction, update.Done, update.Total
		m.mu.Unlock()
		relay.take(update)
	})
	close(stopTicker)
	<-tickerDone
	if err == nil {

		relay.flush(true)
	}
	if err != nil {
		if errors.Is(err, errJobUnanswered) {

			unanswered := func(current *service) bool { return current == svc }
			if ctx.Err() != nil {
				go m.stop(svc.id, "job_unanswered", unanswered)
			} else {
				m.stop(svc.id, "job_unanswered", unanswered)
			}
			return nil, err
		}
		m.mu.Lock()
		stopped := svc.state != "ready"
		m.mu.Unlock()
		if stopped {
			return nil, failf(CodeNotFound, false, "the service %s was stopped during the job", request.ServiceID)
		}
		return nil, codeOf(err, CodeProgramFailed)
	}
	outRoot, err := workRoot.OpenRoot(jobDir + "/out")
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "the job's outDir is no longer a folder of the working folder")
	}
	defer outRoot.Close()
	outputs, err := checkJobOutputs(outRoot, operation.Output, outputSites, result.Outputs)
	if err != nil {
		return nil, err
	}
	var refs map[string]FileRef
	if auth.Room() {
		refs, err = m.publishJobObjects(filesCtx, outRoot, auth.Files, outputs, request)
		err = cancelled(err)
	} else {
		refs, err = m.keepJobOutputs(ctx, outRoot, staging, outputs, request, confidential)
	}
	if err != nil {
		return nil, err
	}
	relay.recordView(refs)
	reply := JobResult{JobID: request.JobID, Outputs: refs, DurationMS: m.now().Sub(started).Milliseconds()}
	encoded, err := json.Marshal(reply)
	if err != nil || len(encoded) > MaxControlFrameBytes-4096 || reply.Validate() != nil {
		return nil, failf(CodeProgramFailed, false, "the job's result does not fit one control frame")
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, failf(CodeProgramFailed, false, "the job's result is not JSON: %v", err)
	}
	return decoded, nil
}

func singleFileSites(schema json.RawMessage) (map[string]SchemaField, error) {
	fields, err := SchemaFields(schema)
	if err != nil {
		return nil, err
	}
	sites := map[string]SchemaField{}
	for _, field := range fields {
		if field.File != nil && field.Field != "" && !field.Item {
			sites[field.Field] = field
		}
	}
	return sites, nil
}

func requiredFields(schema json.RawMessage) []string {
	object, err := schemaObject(schema)
	if err != nil {
		return nil
	}
	names := []string{}
	if required, ok := object["required"].([]any); ok {
		for _, entry := range required {
			if name, ok := entry.(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

func checkJobFields(schema json.RawMessage, sites map[string]SchemaField, request JobRequest) error {
	for _, field := range sortedNames(request.Inputs) {
		if _, file := sites[field]; !file {
			return invalidf("input %s is not a file field of operation %s", field, request.Operation)
		}
	}
	for _, field := range sortedNames(request.Parameters) {
		if _, file := sites[field]; file {
			return invalidf("parameter %s is a file field: it goes in inputs", field)
		}
	}
	for _, name := range requiredFields(schema) {
		_, input := request.Inputs[name]
		_, parameter := request.Parameters[name]
		if !input && !parameter {
			return invalidf("input field %s is required", name)
		}
	}
	return nil
}

func fileSpecLimit(spec *FileSpec) int64 {
	if spec.MaxBytes != nil {
		return *spec.MaxBytes
	}
	return MaxFileBytes
}

func (m *Manager) materializeJob(ctx context.Context, workRoot *os.Root, jobDir string, sites map[string]SchemaField, request JobRequest, auth Authorization) (map[string]string, bool, error) {
	_ = workRoot.RemoveAll(jobDir)
	for _, folder := range []string{jobDir + "/in", jobDir + "/out"} {
		if err := workRoot.MkdirAll(folder, 0o700); err != nil {
			return nil, false, failf(CodeProgramFailed, true, "create the job's folder: %v", err)
		}
	}
	in, err := workRoot.OpenRoot(jobDir + "/in")
	if err != nil {
		return nil, false, failf(CodeProgramFailed, true, "open the job's folder: %v", err)
	}
	defer in.Close()
	files := map[string]*dataFile{}
	defer func() {
		for _, file := range files {
			file.Close()
		}
	}()
	total, confidential := int64(0), false
	for _, field := range sortedNames(request.Inputs) {
		spec := sites[field].File
		var file *dataFile
		var err error
		switch ref := request.Inputs[field]; ref.Kind {
		case "inline":
			file, err = inlineJobFile(ref, spec, "input field "+field)
		case "object":
			file, err = openRoomObject(ctx, auth.Files, ref, spec, fileSpecLimit(spec), "input field "+field)
		default:
			file, err = openDataFile(m.dataFor(auth), ref, spec, fileSpecLimit(spec), "input field "+field)
		}
		if err != nil {
			return nil, false, err
		}
		files[field] = file
		total += file.size
		if total > maxJobInputBytes {
			return nil, false, invalidf("the job's inputs exceed %d bytes", maxJobInputBytes)
		}
		confidential = confidential || file.confidential
	}
	if free, err := freeBytes(workRoot.Name()); err == nil && free < total+jobDiskMargin {
		return nil, false, failf(CodeCapacity, true, "the job's inputs need %d bytes; %d are free", total+jobDiskMargin, free)
	}
	paths := map[string]string{}
	for _, field := range sortedNames(files) {
		file := files[field]
		name := field
		if extension := strings.ToLower(path.Ext(file.name)); fileExtensionPattern.MatchString(extension) {
			name += extension
		}
		if err := copyDataFile(ctx, file, in, name); err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, failf(CodeProgramFailed, true, "copy input field %s: %v", field, err)
		}
		paths[field] = jobDir + "/in/" + name
	}
	return paths, confidential, nil
}

func inlineJobFile(ref FileRef, spec *FileSpec, label string) (*dataFile, error) {
	if !mediaTypeAllowed(spec.MediaTypes, ref.MediaType) {
		return nil, invalidf("%s: media type %s is not one of %s", label, ref.MediaType, strings.Join(spec.MediaTypes, ", "))
	}
	data, err := base64.StdEncoding.DecodeString(ref.Data)
	if err != nil {
		return nil, invalidf("%s: data is not base64", label)
	}
	if limit := fileLimit(spec); int64(len(data)) > limit {
		return nil, invalidf("%s: the file exceeds %d bytes", label, limit)
	}
	name := ref.Name
	if name == "" {
		name = "input" + extensionOf(ref.MediaType)
	}
	return &dataFile{reader: bytes.NewReader(data), closer: io.NopCloser(nil), size: int64(len(data)), mediaType: ref.MediaType, name: name}, nil
}

type jobOutput struct {
	field     string
	path      string
	mediaType string
	size      int64
}

func checkJobOutputs(outRoot *os.Root, schema json.RawMessage, sites map[string]SchemaField, paths map[string]string) ([]jobOutput, error) {
	for _, name := range requiredFields(schema) {
		if _, present := paths[name]; !present {
			return nil, failf(CodeProgramFailed, false, "the job's result has no output %s", name)
		}
	}
	outputs := []jobOutput{}
	seen := map[string]bool{}
	total := int64(0)
	for _, field := range sortedNames(paths) {
		site, file := sites[field]
		if !file {
			return nil, failf(CodeProgramFailed, false, "output %s is not a file field of the operation", field)
		}
		relative := paths[field]
		if seen[relative] {
			return nil, failf(CodeProgramFailed, false, "two outputs name %s", relative)
		}
		seen[relative] = true
		opened, info, err := openRegularIn(outRoot, relative)
		if err != nil {
			return nil, failf(CodeProgramFailed, false, "output %s: %s is not a regular file the program wrote under outDir", field, relative)
		}
		opened.Close()
		if limit := fileSpecLimit(site.File); info.Size() > limit {
			return nil, failf(CodeProgramFailed, false, "output %s: the file is %d bytes, over %d", field, info.Size(), limit)
		}
		total += info.Size()
		if total > maxJobOutputBytes {
			return nil, failf(CodeProgramFailed, false, "the job's outputs exceed %d bytes", maxJobOutputBytes)
		}
		mediaType := mediaTypeOfName(relative)
		if types := site.File.MediaTypes; !mediaTypeAllowed(types, mediaType) && len(types) == 1 && !strings.HasSuffix(types[0], "/*") && path.Ext(relative) == "" {

			mediaType = types[0]
		}
		if !mediaTypeAllowed(site.File.MediaTypes, mediaType) {
			return nil, failf(CodeProgramFailed, false, "output %s: media type %s is not one of %s", field, mediaType, strings.Join(site.File.MediaTypes, ", "))
		}
		outputs = append(outputs, jobOutput{field: field, path: relative, mediaType: mediaType, size: info.Size()})
	}
	return outputs, nil
}

func (m *Manager) keepJobOutputs(ctx context.Context, outRoot *os.Root, staging string, outputs []jobOutput, request JobRequest, confidential bool) (map[string]FileRef, error) {
	refs := map[string]FileRef{}
	if len(outputs) == 0 {
		return refs, nil
	}
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, failf(CodeProgramFailed, true, "stage the job's outputs: %v", err)
	}
	target := filepath.Join(staging, "version")
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, failf(CodeProgramFailed, true, "stage the job's outputs: %v", err)
	}
	hash := sha256.New()
	counter := &countingWriter{}
	writer := io.MultiWriter(file, hash, counter)
	mediaType := outputs[0].mediaType
	if len(outputs) == 1 {
		err = copyJobOutput(ctx, outRoot, outputs[0], writer)
	} else {
		mediaType = TarMediaType
		archive := tar.NewWriter(writer)
		for _, output := range outputs {
			header := &tar.Header{Typeflag: tar.TypeReg, Name: output.path, Mode: 0o644, Size: output.size, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
			if err = archive.WriteHeader(header); err != nil {
				break
			}
			if err = copyJobOutput(ctx, outRoot, output, archive); err != nil {
				break
			}
		}
		if err == nil {
			err = archive.Close()
		}
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, codeOf(err, CodeProgramFailed)
	}
	version, err := m.data.KeepDataset(ctx, target, DatasetVersion{Dataset: request.Output.Dataset, SHA256: hex.EncodeToString(hash.Sum(nil)),
		SizeBytes: counter.count, MediaType: mediaType, Confidential: confidential}, request.JobID, request.Operation)
	switch {
	case errors.Is(err, ErrStoreFull):
		return nil, failf(CodeCapacity, false, "the dataset store of this agent is full")
	case err != nil:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, failf(CodeProgramFailed, true, "the dataset store cannot keep the job's outputs: %v", err)
	}
	m.logf("model service job %s kept %s v%d (%d bytes, %s)", request.JobID, version.Dataset, version.Version, version.SizeBytes, version.MediaType)
	for _, output := range outputs {
		number := version.Version
		ref := FileRef{Kind: "dataset", Dataset: version.Dataset, Version: &number}
		if len(outputs) > 1 {
			ref.Path = output.path
		}
		refs[output.field] = ref
	}
	return refs, nil
}

func copyJobOutput(ctx context.Context, outRoot *os.Root, output jobOutput, writer io.Writer) error {
	file, info, err := openRegularIn(outRoot, output.path)
	if err != nil {
		return failf(CodeProgramFailed, false, "output %s: %s is no longer a regular file", output.field, output.path)
	}
	defer file.Close()
	if info.Size() != output.size {
		return failf(CodeProgramFailed, false, "output %s: %s changed after the job's result", output.field, output.path)
	}
	written, err := io.Copy(writer, io.LimitReader(contextReader{ctx: ctx, reader: file}, output.size+1))
	if err != nil {
		return err
	}
	if written != output.size {
		return failf(CodeProgramFailed, false, "output %s: %s changed after the job's result", output.field, output.path)
	}
	return nil
}
