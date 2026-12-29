package modelserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var (
	operationNamePattern       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	fieldNamePattern           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
	formatIDPattern            = regexp.MustCompile(`^[a-z0-9][a-z0-9./+-]{0,63}$`)
	mediaTypePattern           = regexp.MustCompile(`^[a-z]+/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
	mediaTypeOrWildcardPattern = regexp.MustCompile(`^[a-z]+/([a-z0-9][a-z0-9!#$&^_.+-]{0,126}|\*)$`)
	huggingFaceTagPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	packagePattern             = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._-]*$`)
	scopePattern               = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]*$`)
	versionPattern             = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sha256Pattern              = regexp.MustCompile(`^[a-f0-9]{64}$`)
	hubHostPattern             = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	hubNumericLabelPattern     = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)$`)
	hubIPv4Pattern             = regexp.MustCompile(`^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$`)
	digestRefPattern           = regexp.MustCompile(`^\S+@sha256:[a-f0-9]{64}$`)
	artifactURLPattern         = regexp.MustCompile(`^https?://\S+$`)
	repoPattern                = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	revisionPattern            = regexp.MustCompile(`^[a-f0-9]{40}$`)
	storeNamePattern           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	opaqueIDPattern            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	executablePattern          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	programErrorCodePattern    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	exampleFilePathPattern     = regexp.MustCompile(`^examples/[A-Za-z0-9._/-]{1,247}$`)
	base64Pattern              = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)
	paddedBase64Pattern        = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`)
	globCharsPattern           = regexp.MustCompile(`^[\x20-\x7E]{1,256}$`)
	containerPlatformPattern   = regexp.MustCompile(`^linux/[a-z0-9]+$`)
	hostPlatformPattern        = regexp.MustCompile(`^[a-z]+/[a-z0-9]+$`)
	serviceIDPattern           = regexp.MustCompile(`^msvc_[a-z0-9]{8,40}$`)
	requestIDPattern           = regexp.MustCompile(`^mreq_[a-z0-9]{8,40}$`)
	jobIDPattern               = regexp.MustCompile(`^mjob_[a-z0-9]{8,40}$`)
	attachmentIDPattern        = regexp.MustCompile(`^mmed_[a-z0-9]{8,40}$`)
)

func invalidf(format string, args ...any) *Error {
	return failf(CodeInputInvalid, false, format, args...)
}

func safeRelativePath(value string) bool { return safeRelativePathWithin(value, MaxModelPathChars) }

func safeRelativePathWithin(value string, maxChars int) bool {
	if value == "" || jsLength(value) > maxChars || strings.HasPrefix(value, "/") || strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func SafeGlob(value string) bool {
	return globCharsPattern.MatchString(value) && safeRelativePathWithin(value, 256)
}

func framePath(value string) bool {
	if value == "" || jsLength(value) > 1024 || strings.ContainsRune(value, 0) || strings.Contains(value, "\\") {
		return false
	}
	return !slices.Contains(strings.Split(value, "/"), "..")
}

func textWithin(value string, minChars, maxChars int) bool {
	length := jsLength(value)
	return length >= minChars && length <= maxChars
}

type Manifest struct {
	Schema     string               `json:"schema"`
	Formats    []Format             `json:"formats"`
	Match      *Match               `json:"match,omitempty"`
	Operations map[string]Operation `json:"operations"`
	Resources  *Resources           `json:"resources,omitempty"`
	Runtimes   Runtimes             `json:"runtimes"`

	Concurrency *Concurrency `json:"concurrency,omitempty"`

	Split *Split `json:"split,omitempty"`

	raw json.RawMessage
}

type Concurrency struct {
	Max int `json:"max"`
}

func (manifest Manifest) MaxRequests() int {
	if manifest.Concurrency == nil || manifest.Concurrency.Max < 1 {
		return 1
	}
	return manifest.Concurrency.Max
}

func (manifest *Manifest) UnmarshalJSON(data []byte) error {
	type plain Manifest
	var decoded plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*manifest = Manifest(decoded)
	manifest.raw = append(json.RawMessage(nil), data...)
	return nil
}

func (manifest Manifest) MarshalJSON() ([]byte, error) {
	return manifest.Raw(), nil
}

func (manifest Manifest) Raw() json.RawMessage {
	if len(manifest.raw) > 0 {
		return manifest.raw
	}
	type plain Manifest
	data, _ := json.Marshal(plain(manifest))
	return data
}

type Format struct {
	ID    string      `json:"id"`
	Title *string     `json:"title,omitempty"`
	Match FormatMatch `json:"match"`
}

type FormatMatch struct {
	Files      []string     `json:"files"`
	Entry      *FormatEntry `json:"entry,omitempty"`
	Companions []string     `json:"companions,omitempty"`
	Ignore     []string     `json:"ignore,omitempty"`
}

type FormatEntry struct {
	Prefer  []string `json:"prefer,omitempty"`
	Pattern *string  `json:"pattern,omitempty"`
	Pick    *string  `json:"pick,omitempty"`
}

type Match struct {
	HuggingFace *HuggingFaceMatch `json:"huggingface,omitempty"`
	Formats     []string          `json:"formats,omitempty"`
	Priority    int               `json:"priority,omitempty"`
}

type HuggingFaceMatch struct {
	PipelineTags []string `json:"pipelineTags,omitempty"`
	Libraries    []string `json:"libraries,omitempty"`
}

type Operation struct {
	Mode        string             `json:"mode"`
	Title       *string            `json:"title,omitempty"`
	Description *string            `json:"description,omitempty"`
	Input       json.RawMessage    `json:"input"`
	Output      json.RawMessage    `json:"output"`
	UI          *OperationUI       `json:"ui,omitempty"`
	Examples    []OperationExample `json:"examples,omitempty"`

	Progress *OperationProgress `json:"progress,omitempty"`
}

type OperationProgress struct {
	Preview *PreviewSpec `json:"preview,omitempty"`
}

type PreviewSpec struct {
	MediaTypes []string `json:"mediaTypes"`
	MaxBytes   *int64   `json:"maxBytes,omitempty"`
}

type JobPreview struct {
	MediaType string `json:"mediaType"`
	Data      string `json:"data"`
}

func (preview JobPreview) DecodedBytes() int {
	return base64DecodedBytes(preview.Data)
}

func base64DecodedBytes(data string) int {
	padding := 0
	if strings.HasSuffix(data, "==") {
		padding = 2
	} else if strings.HasSuffix(data, "=") {
		padding = 1
	}
	return len(data)/4*3 - padding
}

func (preview JobPreview) validate() error {
	if !contains(PreviewMediaTypes, preview.MediaType) {
		return fmt.Errorf("a preview's media type is one of %s", strings.Join(PreviewMediaTypes, ", "))
	}
	if len(preview.Data) < 4 || len(preview.Data) > MaxJobPreviewDataChars || !paddedBase64Pattern.MatchString(preview.Data) {
		return errors.New("a preview's data is padded base64")
	}
	if preview.DecodedBytes() > MaxJobPreviewBytes {
		return fmt.Errorf("a preview decodes to at most %d bytes", MaxJobPreviewBytes)
	}
	return nil
}

func (operation Operation) PreviewIssue(preview JobPreview) error {
	if operation.Mode != ModeJob || operation.Progress == nil || operation.Progress.Preview == nil {
		return errors.New("the operation declares no progress.preview")
	}
	spec := operation.Progress.Preview
	if !contains(spec.MediaTypes, preview.MediaType) {
		return fmt.Errorf("media type %s is not one of the operation's previews", preview.MediaType)
	}
	if spec.MaxBytes != nil && int64(preview.DecodedBytes()) > *spec.MaxBytes {
		return fmt.Errorf("the preview exceeds the operation's %d bytes", *spec.MaxBytes)
	}
	return nil
}

type OperationUI struct {
	Live  *bool   `json:"live,omitempty"`
	Role  *string `json:"role,omitempty"`
	Group *string `json:"group,omitempty"`
	Label *string `json:"label,omitempty"`
}

type OperationExample struct {
	Title string          `json:"title"`
	Input json.RawMessage `json:"input"`
}

type Split struct {
	Modes []string    `json:"modes"`
	Lanes *SplitLanes `json:"lanes,omitempty"`
}

type SplitLanes struct {
	Feed *SplitLane `json:"feed"`
	Fwd  *SplitLane `json:"fwd"`
	Out  *SplitLane `json:"out"`
}

type SplitLane struct {
	FrameBytes int64 `json:"frameBytes"`
}

var SplitModes = []string{"whole", "slice", "head"}

const (
	MinSplitFrameBytes = 1024
	MaxSplitFrameBytes = 16 << 20
)

func (split Split) validate() error {
	if len(split.Modes) < 1 || len(split.Modes) > len(SplitModes) {
		return invalidf("split.modes lists 1 to %d modes", len(SplitModes))
	}
	seen := map[string]bool{}
	for _, mode := range split.Modes {
		if !contains(SplitModes, mode) {
			return invalidf("split mode %q is unknown", mode)
		}
		if seen[mode] {
			return invalidf("split mode %s is listed twice", mode)
		}
		seen[mode] = true
	}
	if !seen["whole"] {
		return invalidf("split.modes include whole: every predict action serves a whole model")
	}
	if seen["slice"] != seen["head"] {
		return invalidf("split modes slice and head go together")
	}
	if seen["slice"] != (split.Lanes != nil) {
		return invalidf("split.lanes are declared with slice, and only with it")
	}
	if lanes := split.Lanes; lanes != nil {
		for _, lane := range []struct {
			name string
			lane *SplitLane
		}{{"feed", lanes.Feed}, {"fwd", lanes.Fwd}, {"out", lanes.Out}} {
			if lane.lane == nil {
				return invalidf("split.lanes.%s is required", lane.name)
			}
			if lane.lane.FrameBytes < MinSplitFrameBytes || lane.lane.FrameBytes > MaxSplitFrameBytes {
				return invalidf("split.lanes.%s.frameBytes is within %d and %d", lane.name, MinSplitFrameBytes, MaxSplitFrameBytes)
			}
		}
	}
	return nil
}

type Resources struct {
	MemoryMiB         *int64  `json:"memoryMiB,omitempty"`
	ModelMemoryFactor float64 `json:"modelMemoryFactor,omitempty"`
	LoadSeconds       int     `json:"loadSeconds,omitempty"`

	CPUMillis *int64 `json:"cpuMillis,omitempty"`
}

const (
	MinManifestCPUMillis = 1000
	MaxManifestCPUMillis = 256000
)

type Runtimes struct {
	Container *ContainerRuntime `json:"container,omitempty"`
	Host      *HostRuntime      `json:"host,omitempty"`
}

type ContainerRuntime struct {
	Image      string   `json:"image"`
	Entrypoint []string `json:"entrypoint,omitempty"`
	Command    []string `json:"command"`
	Platforms  []string `json:"platforms"`
	GPU        []string `json:"gpu,omitempty"`

	Variants []ContainerVariant `json:"variants,omitempty"`
}

type ContainerVariant struct {
	GPU       string   `json:"gpu"`
	Image     string   `json:"image"`
	Platforms []string `json:"platforms"`
}

type HostRuntime struct {
	Platforms    []string `json:"platforms"`
	Command      []string `json:"command"`
	Python       string   `json:"python,omitempty"`
	Requirements []string `json:"requirements,omitempty"`
	Executables  []string `json:"executables,omitempty"`
	GPU          []string `json:"gpu,omitempty"`
}

type FileSpec struct {
	MediaTypes []string `json:"mediaTypes"`
	MaxBytes   *int64   `json:"maxBytes,omitempty"`

	Resize *string `json:"resize,omitempty"`
}

type MediaSpec struct {
	Kind      string `json:"kind"`
	MaxFPS    *int   `json:"maxFps,omitempty"`
	MaxWidth  *int   `json:"maxWidth,omitempty"`
	MaxHeight *int   `json:"maxHeight,omitempty"`
}

func ParseManifest(data []byte) (Manifest, error) {
	var manifest Manifest
	if err := decodeStrict(data, &manifest); err != nil {
		return Manifest{}, invalidf("manifest: %v", err)
	}
	return manifest, manifest.Validate()
}

func (manifest Manifest) Validate() error {
	if manifest.Schema != SchemaID {
		return invalidf("the manifest is not %s", SchemaID)
	}
	if compactJSONBytes(manifest.Raw()) > MaxManifestBytes {
		return invalidf("the manifest exceeds %d bytes", MaxManifestBytes)
	}
	if len(manifest.Formats) < 1 || len(manifest.Formats) > MaxFormats {
		return invalidf("a manifest declares 1 to %d formats", MaxFormats)
	}
	ids := map[string]bool{}
	for _, format := range manifest.Formats {
		if err := format.validate(); err != nil {
			return err
		}
		if ids[format.ID] {
			return invalidf("format %s is declared twice", format.ID)
		}
		ids[format.ID] = true
	}
	if match := manifest.Match; match != nil {
		if hf := match.HuggingFace; hf != nil {
			if hf.PipelineTags == nil && hf.Libraries == nil {
				return invalidf("match.huggingface needs pipelineTags or libraries")
			}
			for _, list := range [][]string{hf.PipelineTags, hf.Libraries} {
				if list != nil && (len(list) < 1 || len(list) > 32) {
					return invalidf("match.huggingface lists 1 to 32 values")
				}
				for _, value := range list {
					if !huggingFaceTagPattern.MatchString(value) {
						return invalidf("match.huggingface value %q is invalid", value)
					}
				}
			}
		}
		if match.Formats != nil && (len(match.Formats) < 1 || len(match.Formats) > MaxFormats) {
			return invalidf("match.formats lists 1 to %d formats", MaxFormats)
		}
		for _, id := range match.Formats {
			if !formatIDPattern.MatchString(id) || !ids[id] {
				return invalidf("match.formats names %q, which the manifest does not declare", id)
			}
		}
		if match.Priority < -1000 || match.Priority > 1000 {
			return invalidf("match.priority is within -1000 and 1000")
		}
	}
	if len(manifest.Operations) < 1 || len(manifest.Operations) > MaxOperations {
		return invalidf("a manifest declares 1 to %d operations", MaxOperations)
	}
	for _, name := range sortedNames(manifest.Operations) {
		if !operationNamePattern.MatchString(name) {
			return failf(CodeInputInvalid, false, "operation name %q is not allowed", name)
		}
		if err := manifest.Operations[name].validate(name); err != nil {
			return err
		}
	}

	labels := map[[2]string]string{}
	for _, name := range sortedNames(manifest.Operations) {
		ui := manifest.Operations[name].UI
		if ui == nil || ui.Group == nil || ui.Label == nil {
			continue
		}
		key := [2]string{*ui.Group, *ui.Label}
		if other, taken := labels[key]; taken {
			return invalidf("operations %s and %s of group %s share the label %q", other, name, *ui.Group, *ui.Label)
		}
		labels[key] = name
	}
	if resources := manifest.Resources; resources != nil {
		if resources.MemoryMiB != nil && (*resources.MemoryMiB < 16 || *resources.MemoryMiB > 1<<20) {
			return invalidf("resources.memoryMiB is within 16 and %d", 1<<20)
		}
		if resources.ModelMemoryFactor < 0 || resources.ModelMemoryFactor > 16 {
			return invalidf("resources.modelMemoryFactor is within 0 and 16")
		}
		if resources.LoadSeconds < 0 || resources.LoadSeconds > 86400 {
			return invalidf("resources.loadSeconds is within 0 and 86400")
		}
		if cpu := resources.CPUMillis; cpu != nil && (*cpu < MinManifestCPUMillis || *cpu > MaxManifestCPUMillis || *cpu%1000 != 0) {
			return invalidf("resources.cpuMillis is a multiple of 1000 within %d and %d", MinManifestCPUMillis, MaxManifestCPUMillis)
		}
	}
	if concurrency := manifest.Concurrency; concurrency != nil {
		if concurrency.Max < 1 || concurrency.Max > MaxConcurrency {
			return invalidf("concurrency.max is an integer within 1 and %d", MaxConcurrency)
		}

		for _, name := range sortedNames(manifest.Operations) {
			operation := manifest.Operations[name]
			if operation.Mode != ModeCall && operation.Mode != ModeStream {
				continue
			}
			fields, _ := SchemaFields(operation.Output)
			for _, field := range fields {
				if field.File != nil {
					return invalidf("operation %s returns files: a manifest with concurrency returns no files from a call or stream operation", name)
				}
			}
		}
	}
	if manifest.Split != nil {
		if err := manifest.Split.validate(); err != nil {
			return err
		}
	}
	return manifest.Runtimes.validate()
}

func (format Format) validate() error {
	if !formatIDPattern.MatchString(format.ID) {
		return invalidf("format id %q is invalid", format.ID)
	}
	if format.Title != nil && !textWithin(*format.Title, 1, 128) {
		return invalidf("format %s: title is 1 to 128 characters", format.ID)
	}
	match := format.Match
	if err := checkGlobs(match.Files, 1, 16, "match.files"); err != nil {
		return invalidf("format %s: %v", format.ID, err)
	}
	if err := checkGlobs(match.Companions, 0, 32, "match.companions"); err != nil {
		return invalidf("format %s: %v", format.ID, err)
	}
	if err := checkGlobs(match.Ignore, 0, 32, "match.ignore"); err != nil {
		return invalidf("format %s: %v", format.ID, err)
	}
	if entry := match.Entry; entry != nil {
		if err := checkGlobs(entry.Prefer, 0, 16, "match.entry.prefer"); err != nil {
			return invalidf("format %s: %v", format.ID, err)
		}
		if entry.Pattern != nil && !SafeGlob(*entry.Pattern) {
			return invalidf("format %s: match.entry.pattern %q is not a safe relative glob", format.ID, *entry.Pattern)
		}
		if entry.Pick != nil && !contains(EntryPicks, *entry.Pick) {
			return invalidf("format %s: match.entry.pick %q is not one of %s", format.ID, *entry.Pick, strings.Join(EntryPicks, ", "))
		}
		if len(entry.Prefer) == 0 && entry.Pattern == nil {
			return invalidf("format %s: an entry needs prefer or pattern", format.ID)
		}
	}
	return nil
}

func checkGlobs(globs []string, minimum, maximum int, name string) error {
	if len(globs) < minimum || len(globs) > maximum {
		return fmt.Errorf("%s lists %d to %d globs", name, minimum, maximum)
	}
	for _, glob := range globs {
		if !SafeGlob(glob) {
			return fmt.Errorf("%s: %q is not a safe relative glob", name, glob)
		}
	}
	return nil
}

func (runtimes Runtimes) validate() error {
	if runtimes.Container == nil && runtimes.Host == nil {
		return invalidf("a manifest declares at least one runtime")
	}
	if container := runtimes.Container; container != nil {
		if !digestRefPattern.MatchString(container.Image) {
			return invalidf("the container image is not pinned by digest")
		}
		if len(container.Entrypoint) > 32 || !textsWithin(container.Entrypoint, 0, 1024) {
			return invalidf("the container entrypoint is invalid")
		}
		if len(container.Command) < 1 || len(container.Command) > 64 || !textsWithin(container.Command, 0, 1024) {
			return invalidf("the container command is 1 to 64 arguments")
		}
		if err := checkPlatforms(container.Platforms, containerPlatformPattern); err != nil {
			return err
		}
		if err := checkGPUs(container.GPU); err != nil {
			return err
		}
		if err := checkVariants(container); err != nil {
			return err
		}
	}
	if host := runtimes.Host; host != nil {
		if err := checkPlatforms(host.Platforms, hostPlatformPattern); err != nil {
			return err
		}
		if len(host.Command) < 1 || len(host.Command) > 64 || !textsWithin(host.Command, 0, 1024) {
			return invalidf("the host command is 1 to 64 arguments")
		}
		if host.Python != "" && !textWithin(host.Python, 1, 16) {
			return invalidf("host python is invalid")
		}
		if len(host.Requirements) > 64 {
			return invalidf("too many host requirements")
		}
		for _, requirement := range host.Requirements {
			if !textWithin(requirement, 1, 200) || strings.ContainsAny(requirement, "\n\r") || strings.HasPrefix(strings.TrimSpace(requirement), "-") {
				return invalidf("host requirement %q is invalid", requirement)
			}
		}
		if len(host.Executables) > 16 {
			return invalidf("too many host executables")
		}
		for _, executable := range host.Executables {
			if !executablePattern.MatchString(executable) {
				return invalidf("host executable %q is invalid", executable)
			}
		}
		if err := checkGPUs(host.GPU); err != nil {
			return err
		}
	}
	return nil
}

func textsWithin(values []string, minChars, maxChars int) bool {
	for _, value := range values {
		if !textWithin(value, minChars, maxChars) {
			return false
		}
	}
	return true
}

func checkPlatforms(platforms []string, pattern *regexp.Regexp) error {
	if len(platforms) < 1 || len(platforms) > 8 {
		return invalidf("a runtime lists 1 to 8 platforms")
	}
	for _, platform := range platforms {
		if !pattern.MatchString(platform) {
			return invalidf("platform %q is invalid", platform)
		}
	}
	return nil
}

func checkVariants(container *ContainerRuntime) error {
	if container.Variants == nil {
		return nil
	}
	if len(container.Variants) < 1 || len(container.Variants) > 4 {
		return invalidf("a container lists 1 to 4 variants")
	}
	seen := map[string]bool{}
	for _, variant := range container.Variants {
		if variant.GPU == "none" || !contains(GPUKinds, variant.GPU) {
			return invalidf("a variant's gpu %q is not one of %s", variant.GPU, strings.Join(GPUKinds[1:], ", "))
		}
		if seen[variant.GPU] || contains(container.GPU, variant.GPU) {
			return invalidf("gpu %q has two container images", variant.GPU)
		}
		seen[variant.GPU] = true
		if !digestRefPattern.MatchString(variant.Image) {
			return invalidf("the %s variant's image is not pinned by digest", variant.GPU)
		}
		if err := checkPlatforms(variant.Platforms, containerPlatformPattern); err != nil {
			return err
		}
	}
	return nil
}

func checkGPUs(gpus []string) error {
	if gpus != nil && (len(gpus) < 1 || len(gpus) > 3) {
		return invalidf("a runtime lists 1 to 3 gpu kinds")
	}
	for _, gpu := range gpus {
		if !contains(GPUKinds, gpu) {
			return invalidf("gpu %q is not one of %s", gpu, strings.Join(GPUKinds, ", "))
		}
	}
	return nil
}

func sortedNames[T any](values map[string]T) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type SchemaField struct {
	Field  string
	Item   bool
	File   *FileSpec
	Media  *MediaSpec
	Stream bool
	Widget string
	Over   string
}

type schemaSite int

const (
	siteNone schemaSite = iota
	siteRoot
	siteField
	siteItem
)

func (operation Operation) validate(name string) error {
	input, err := schemaObject(operation.Input)
	if err != nil {
		return invalidf("operation %s: input %v", name, err)
	}
	output, err := schemaObject(operation.Output)
	if err != nil {
		return invalidf("operation %s: output %v", name, err)
	}
	if !contains(Modes, operation.Mode) {
		return invalidf("operation %s: mode %q is not one of %s", name, operation.Mode, strings.Join(Modes, ", "))
	}
	if operation.Title != nil && !textWithin(*operation.Title, 1, 128) {
		return invalidf("operation %s: title is 1 to 128 characters", name)
	}
	if operation.Description != nil && !textWithin(*operation.Description, 1, 2000) {
		return invalidf("operation %s: description is 1 to 2000 characters", name)
	}
	inputFields := map[string]bool{}
	for field := range topLevelProperties(input) {
		inputFields[field] = true
	}
	if err := checkOperationSchema(input, "input", operation.Mode, inputFields); err != nil {
		return invalidf("operation %s: input: %v", name, err)
	}
	if err := checkOperationSchema(output, "output", operation.Mode, inputFields); err != nil {
		return invalidf("operation %s: output: %v", name, err)
	}
	if _, media := input["x-beam-media"].(map[string]any); operation.Mode == ModeMedia && !media {
		return invalidf("operation %s: a media operation's input is an x-beam-media stream", name)
	}
	if operation.Mode == ModeStream {
		properties := topLevelProperties(output)
		streams := 0
		for _, field := range schemaFields(output) {
			if !field.Stream {
				continue
			}
			streams++
			if property, _ := properties[field.Field].(map[string]any); !streamableType(property["type"]) {
				return invalidf("operation %s: x-beam-stream field %s is not a string: its type, when set, is or lists \"string\"", name, field.Field)
			}
		}
		if streams < 1 || streams > MaxStreamFields {
			return invalidf("operation %s: a stream operation has 1 to %d x-beam-stream output fields", name, MaxStreamFields)
		}
		if _, primary := StreamFields(operation.Output); primary == "" {
			return invalidf("operation %s: no x-beam-stream field can be the answer (content, or a field whose widget is not reasoning)", name)
		}
	}
	if ui := operation.UI; ui != nil {
		if ui.Live == nil && ui.Role == nil && ui.Group == nil && ui.Label == nil {
			return invalidf("operation %s: ui sets live, role, group or label", name)
		}
		if ui.Role != nil && !contains(OperationRoles, *ui.Role) {
			return invalidf("operation %s: ui.role %q is not one of %s", name, *ui.Role, strings.Join(OperationRoles, ", "))
		}
		if ui.Group != nil && !operationNamePattern.MatchString(*ui.Group) {
			return invalidf("operation %s: ui.group %q is not an operation name", name, *ui.Group)
		}
		if ui.Label != nil && !textWithin(*ui.Label, 1, MaxOperationLabelChars) {
			return invalidf("operation %s: ui.label is 1 to %d characters", name, MaxOperationLabelChars)
		}
		if ui.Live != nil && operation.Mode != ModeCall {
			return invalidf("operation %s: ui.live applies to call operations", name)
		}
		if ui.Role != nil && operation.Mode != ModeCall {
			return invalidf("operation %s: ui.role applies to call operations", name)
		}
		if ui.Role != nil && *ui.Role == "info" && ui.Group != nil {
			return invalidf("operation %s: an informational operation is not grouped", name)
		}
		if ui.Label != nil && ui.Group == nil {
			return invalidf("operation %s: ui.label names the operation in its group: it needs ui.group", name)
		}
	}
	if progress := operation.Progress; progress != nil {
		if operation.Mode != ModeJob {
			return invalidf("operation %s: progress applies to job operations", name)
		}
		if progress.Preview == nil {
			return invalidf("operation %s: progress declares preview", name)
		}
		spec := progress.Preview
		if len(spec.MediaTypes) < 1 || len(spec.MediaTypes) > len(PreviewMediaTypes) {
			return invalidf("operation %s: progress.preview lists 1 to %d media types", name, len(PreviewMediaTypes))
		}
		seen := map[string]bool{}
		for _, mediaType := range spec.MediaTypes {
			if !contains(PreviewMediaTypes, mediaType) || seen[mediaType] {
				return invalidf("operation %s: progress.preview media types are %s, each once", name, strings.Join(PreviewMediaTypes, ", "))
			}
			seen[mediaType] = true
		}
		if spec.MaxBytes == nil || *spec.MaxBytes < 1 || *spec.MaxBytes > MaxJobPreviewBytes {
			return invalidf("operation %s: progress.preview.maxBytes is within 1 and %d", name, MaxJobPreviewBytes)
		}
	}
	if operation.Examples != nil {
		if len(operation.Examples) < 1 || len(operation.Examples) > MaxOperationExamples {
			return invalidf("operation %s: examples lists 1 to %d examples", name, MaxOperationExamples)
		}
		if operation.Mode == ModeMedia {
			return invalidf("operation %s: a media operation has no examples", name)
		}
		for index, example := range operation.Examples {
			if err := checkExample(input, example); err != nil {
				return invalidf("operation %s: examples[%d]: %v", name, index, err)
			}
		}
	}
	return nil
}

func ExampleFilePath(value string) bool {
	return exampleFilePathPattern.MatchString(value) && safeRelativePathWithin(value, 256)
}

func checkExample(schema map[string]any, example OperationExample) error {
	if !textWithin(example.Title, 1, 128) {
		return errors.New("title is 1 to 128 characters")
	}
	value, err := schemaObject(example.Input)
	if err != nil {
		return fmt.Errorf("input %v", err)
	}
	declared, hasProperties := schema["properties"].(map[string]any)
	if required, ok := schema["required"].([]any); ok {
		for _, entry := range required {
			if name, isName := entry.(string); isName {
				if _, present := value[name]; !present {
					return fmt.Errorf("the example sets no %q", name)
				}
			}
		}
	}
	for _, name := range sortedNames(value) {
		property, isDeclared := declared[name]
		if !fieldNamePattern.MatchString(name) || (hasProperties && !isDeclared) {
			return fmt.Errorf("%q is not a field of the operation's input", name)
		}
		object, _ := property.(map[string]any)
		_, own := object["x-beam-file"]
		items, _ := object["items"].(map[string]any)
		_, listed := items["x-beam-file"]
		switch {
		case own:
			if path, ok := value[name].(string); !ok || !ExampleFilePath(path) {
				return fmt.Errorf("%s: a file field's example is a path under examples/", name)
			}
		case listed:
			paths, ok := value[name].([]any)
			if !ok || len(paths) < 1 || len(paths) > MaxOperationExamples {
				return fmt.Errorf("%s: a file list's example is 1 to %d paths under examples/", name, MaxOperationExamples)
			}
			for _, entry := range paths {
				if path, isPath := entry.(string); !isPath || !ExampleFilePath(path) {
					return fmt.Errorf("%s: a file list's example is 1 to %d paths under examples/", name, MaxOperationExamples)
				}
			}
		}
	}
	return nil
}

func schemaObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, errors.New("is required")
	}
	value, err := decodeAny(raw)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("is not a JSON Schema object")
	}
	return object, nil
}

func topLevelProperties(schema map[string]any) map[string]any {
	properties, _ := schema["properties"].(map[string]any)
	return properties
}

func checkOperationSchema(schema map[string]any, side, mode string, inputFields map[string]bool) error {
	if jsonDepth(schema) > MaxSchemaDepth {
		return fmt.Errorf("nests deeper than %d levels", MaxSchemaDepth)
	}
	if properties, present := schema["properties"]; present {
		if _, ok := properties.(map[string]any); !ok {
			return errors.New("properties must be an object")
		}
	}
	for name := range topLevelProperties(schema) {
		if !fieldNamePattern.MatchString(name) || strings.HasPrefix(name, "x-beam-") {
			return fmt.Errorf("field name %q is not allowed", name)
		}
	}
	return visitSchema(schema, siteRoot, side, mode, inputFields)
}

func visitSchema(node any, site schemaSite, side, mode string, inputFields map[string]bool) error {
	switch typed := node.(type) {
	case []any:
		for _, entry := range typed {
			if err := visitSchema(entry, siteNone, side, mode, inputFields); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, key := range sortedNames(typed) {
			value := typed[key]
			if strings.HasPrefix(key, "x-beam-") {
				if err := checkExtension(key, value, site, side, mode, inputFields); err != nil {
					return err
				}
				continue
			}
			if properties, ok := value.(map[string]any); ok && site == siteRoot && key == "properties" {
				for _, name := range sortedNames(properties) {
					if strings.HasPrefix(name, "x-beam-") {
						continue
					}
					if err := visitSchema(properties[name], siteField, side, mode, inputFields); err != nil {
						return err
					}
				}
				continue
			}
			next := siteNone
			if site == siteField && key == "items" {
				next = siteItem
			}
			if err := visitSchema(value, next, side, mode, inputFields); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkExtension(key string, value any, site schemaSite, side, mode string, inputFields map[string]bool) error {
	switch key {
	case "x-beam-file":
		if site != siteField && site != siteItem {
			return errors.New("x-beam-file sits on a top-level field or its items")
		}
		spec, err := parseFileSpec(value)
		if err != nil {
			return fmt.Errorf("x-beam-file: %v", err)
		}
		if spec.Resize != nil {
			images := side == "input"
			for _, mediaType := range spec.MediaTypes {
				images = images && strings.HasPrefix(mediaType, "image/")
			}
			if !images {
				return errors.New("x-beam-file.resize sits on an input file field of images only")
			}
		}
	case "x-beam-media":
		if site != siteRoot || mode != ModeMedia {
			return errors.New("x-beam-media sits on the root of a media operation's schema")
		}
		if _, err := parseMediaSpec(value); err != nil {
			return fmt.Errorf("x-beam-media: %v", err)
		}
	case "x-beam-widget":
		widget, ok := value.(string)
		if site == siteNone {
			return errors.New("x-beam-widget sits on the root, a top-level field or its items")
		}
		if !ok || !contains(Widgets, widget) {
			return errors.New("x-beam-widget is not in the widget catalog")
		}
		if widget == "meta" && (site != siteField || side != "output") {
			return errors.New("the meta widget sits on a top-level output field")
		}
	case "x-beam-over":
		over, ok := value.(string)
		if site != siteField || side != "output" {
			return errors.New("x-beam-over sits on a top-level output field")
		}
		if !ok || !inputFields[over] {
			return errors.New("x-beam-over names no input field")
		}
	case "x-beam-stream":
		if site != siteField || side != "output" || mode != ModeStream {
			return errors.New("x-beam-stream sits on a top-level output field of a stream operation")
		}
		if value != true {
			return errors.New("x-beam-stream is true")
		}
	default:
		return fmt.Errorf("unknown extension %s", key)
	}
	return nil
}

func parseFileSpec(value any) (*FileSpec, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var spec FileSpec
	if err := decodeStrict(data, &spec); err != nil {
		return nil, err
	}
	if len(spec.MediaTypes) < 1 || len(spec.MediaTypes) > 32 {
		return nil, errors.New("lists 1 to 32 mediaTypes")
	}
	for _, mediaType := range spec.MediaTypes {
		if !mediaTypeOrWildcardPattern.MatchString(mediaType) {
			return nil, fmt.Errorf("%q is not a media type", mediaType)
		}
	}
	if spec.MaxBytes != nil && (*spec.MaxBytes < 1 || *spec.MaxBytes > MaxFileBytes) {
		return nil, fmt.Errorf("maxBytes is within 1 and %d", MaxFileBytes)
	}
	if spec.Resize != nil && !contains(FileResizes, *spec.Resize) {
		return nil, fmt.Errorf("resize %q is not one of %s", *spec.Resize, strings.Join(FileResizes, ", "))
	}
	return &spec, nil
}

func parseMediaSpec(value any) (*MediaSpec, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var spec MediaSpec
	if err := decodeStrict(data, &spec); err != nil {
		return nil, err
	}
	if !contains(MediaKinds, spec.Kind) {
		return nil, fmt.Errorf("kind %q is not one of %s", spec.Kind, strings.Join(MediaKinds, ", "))
	}
	within := func(value *int, minimum, maximum int) bool {
		return value == nil || (*value >= minimum && *value <= maximum)
	}
	if !within(spec.MaxFPS, 1, 120) || !within(spec.MaxWidth, 16, 7680) || !within(spec.MaxHeight, 16, 7680) {
		return nil, errors.New("bounds are out of range")
	}
	return &spec, nil
}

func streamableType(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return typed == "string"
	case []any:
		return slices.Contains(typed, any("string"))
	}
	return false
}

func StreamFields(schema json.RawMessage) (fields []string, primary string) {
	sites, err := SchemaFields(schema)
	if err != nil {
		return nil, ""
	}
	for _, site := range sites {
		if !site.Stream || site.Field == "" || site.Item {
			continue
		}
		fields = append(fields, site.Field)
		if primary == "" && site.Widget != "reasoning" {
			primary = site.Field
		}
	}
	if slices.Contains(fields, "content") {
		primary = "content"
	}
	return fields, primary
}

func ChunkField(fields []string, primary string, chunk *ChunkFrame) (string, error) {
	if chunk.fieldSet && chunk.Field == "" {
		return "", invalidf("chunk field is empty: a chunk names a field or carries none")
	}
	field := chunk.Field
	if field == "" {
		field = primary
	}
	if field == "" || !slices.Contains(fields, field) {
		return "", invalidf("chunk field %q is not one of the operation's x-beam-stream fields (%s)", field, strings.Join(fields, ", "))
	}
	return field, nil
}

func SchemaFields(schema json.RawMessage) ([]SchemaField, error) {
	object, err := schemaObject(schema)
	if err != nil {
		return nil, err
	}
	return schemaFields(object), nil
}

func schemaFields(schema map[string]any) []SchemaField {
	site := func(node any, field string, item bool) *SchemaField {
		object, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		entry := SchemaField{Field: field, Item: item, Stream: object["x-beam-stream"] == true}
		if raw, present := object["x-beam-file"]; present {
			entry.File, _ = parseFileSpec(raw)
		}
		if raw, present := object["x-beam-media"]; present {
			entry.Media, _ = parseMediaSpec(raw)
		}
		if widget, ok := object["x-beam-widget"].(string); ok && contains(Widgets, widget) {
			entry.Widget = widget
		}
		entry.Over, _ = object["x-beam-over"].(string)
		if entry.File == nil && entry.Media == nil && !entry.Stream && entry.Widget == "" && entry.Over == "" {
			return nil
		}
		return &entry
	}
	fields := []SchemaField{}
	if root := site(schema, "", false); root != nil {
		fields = append(fields, *root)
	}
	properties := topLevelProperties(schema)
	for _, name := range sortedNames(properties) {
		if own := site(properties[name], name, false); own != nil {
			fields = append(fields, *own)
		}
		if property, ok := properties[name].(map[string]any); ok {
			if items := site(property["items"], name, true); items != nil {
				fields = append(fields, *items)
			}
		}
	}
	return fields
}

func (manifest Manifest) Operation(name string) (Operation, bool) {
	operation, found := manifest.Operations[name]
	return operation, found
}

func (manifest Manifest) HasFormat(id string) bool {
	for _, format := range manifest.Formats {
		if format.ID == id {
			return true
		}
	}
	return false
}

type Program struct {
	Package        string   `json:"package"`
	Version        string   `json:"version"`
	ArtifactSHA256 string   `json:"artifactSha256"`
	ArtifactURL    string   `json:"artifactUrl"`
	Predict        Manifest `json:"predict"`
}

type ModelFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

type ModelSource struct {
	Source string  `json:"source"`
	Format string  `json:"format"`
	Entry  *string `json:"entry,omitempty"`

	Endpoint string `json:"endpoint,omitempty"`

	Repo     string      `json:"repo,omitempty"`
	Revision string      `json:"revision,omitempty"`
	Files    []ModelFile `json:"files,omitempty"`

	Dataset string  `json:"dataset,omitempty"`
	Version int64   `json:"version,omitempty"`
	SHA256  *string `json:"sha256,omitempty"`

	Base *ModelSource `json:"base,omitempty"`
	keys map[string]bool
}

func (model *ModelSource) UnmarshalJSON(data []byte) error {
	type plain ModelSource
	var decoded plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*model = ModelSource(decoded)
	model.keys = objectKeys(data)
	return nil
}

func (model ModelSource) presentKeys() map[string]bool {
	if model.keys != nil {
		return model.keys
	}
	type plain ModelSource
	data, _ := json.Marshal(plain(model))
	return objectKeys(data)
}

func (model ModelSource) EntryPath() string {
	if model.Entry == nil {
		return ""
	}
	return *model.Entry
}

func (model ModelSource) validate(base bool) error {
	keys := model.presentKeys()
	if !formatIDPattern.MatchString(model.Format) {
		return invalidf("model format %q is invalid", model.Format)
	}
	if model.Entry != nil && !safeRelativePath(*model.Entry) {
		return invalidf("model entry %q is not a safe relative path", *model.Entry)
	}
	switch model.Source {
	case "huggingface", "beam-hub":
		hub := model.Source == "beam-hub"
		required, optional := []string{"source", "repo", "revision", "format", "files"}, []string{"entry", "base"}
		if base {
			optional = []string{"entry"}
		}
		if hub {

			required = append(required, "endpoint")
		}
		if err := checkVariant(keys, required, optional); err != nil {
			return invalidf("%s model: %v", model.Source, err)
		}
		if hub && !validHubOrigin(model.Endpoint) {
			return invalidf("beam-hub endpoint must be an https origin as serialized (lowercase, no default port, path, credentials or trailing slash)")
		}
		if !repoPattern.MatchString(model.Repo) || !revisionPattern.MatchString(model.Revision) {
			return invalidf("%s repo or revision (a 40-hex commit) is invalid", model.Source)
		}
		if len(model.Files) < 1 || len(model.Files) > MaxModelFiles {
			return invalidf("%s files must list 1 to %d files", model.Source, MaxModelFiles)
		}
		for _, file := range model.Files {
			if !safeRelativePath(file.Path) || file.Size < 0 || (file.SHA256 != "" && !sha256Pattern.MatchString(file.SHA256)) {
				return invalidf("model file %q is invalid", file.Path)
			}
			if hub && file.SHA256 == "" {
				return invalidf("beam-hub model file %q has no sha256", file.Path)
			}
		}
		if model.Entry != nil && !slices.ContainsFunc(model.Files, func(file ModelFile) bool { return file.Path == *model.Entry }) {
			return invalidf("model entry %q is not one of its files", *model.Entry)
		}
	case "agent-store":
		if base {
			return invalidf("a base model is a Hugging Face or Beam Hub model")
		}
		if err := checkVariant(keys, []string{"source", "dataset", "version", "format"}, []string{"sha256", "entry", "base"}); err != nil {
			return invalidf("agent-store model: %v", err)
		}
		if !storeNamePattern.MatchString(model.Dataset) || model.Version < 1 {
			return invalidf("agent-store dataset and version are invalid")
		}
		if model.SHA256 != nil && !sha256Pattern.MatchString(*model.SHA256) {
			return invalidf("agent-store sha256 is invalid")
		}
	default:
		return invalidf("model source %q is not huggingface, beam-hub or agent-store", model.Source)
	}
	if model.Base != nil {
		if model.Source == "beam-hub" && model.Base.Source == "beam-hub" && model.Base.Endpoint != model.Endpoint {

			return invalidf("a beam-hub model's beam-hub base is on the same Hub")
		}
		if base || (model.Base.Source != "huggingface" && model.Base.Source != "beam-hub") {
			return invalidf("a base model is a Hugging Face or Beam Hub model without a base")
		}
		return model.Base.validate(true)
	}
	return nil
}

func validHubOrigin(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Opaque != "" || parsed.Path != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || "https://"+parsed.Host != value ||
		strings.HasSuffix(parsed.Host, ":") {
		return false
	}
	if !canonicalHubHost(parsed.Hostname(), strings.HasPrefix(parsed.Host, "[")) {
		return false
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 || number == 443 || strconv.Itoa(number) != port {
			return false
		}
	}
	return true
}

func canonicalHubHost(host string, bracketed bool) bool {
	if bracketed {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == "" && whatwgIPv6(ip) == host
	}
	if !hubHostPattern.MatchString(host) {
		return false
	}
	return !hubNumericLabelPattern.MatchString(host[strings.LastIndexByte(host, '.')+1:]) || hubIPv4Pattern.MatchString(host)
}

func whatwgIPv6(ip netip.Addr) string {
	raw := ip.As16()
	var pieces [8]uint16
	for i := range pieces {
		pieces[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	start, length := -1, 1
	for i := 0; i < 8; {
		if pieces[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && pieces[j] == 0 {
			j++
		}
		if j-i > length {
			start, length = i, j-i
		}
		i = j
	}
	var out strings.Builder
	for i := 0; i < 8; i++ {
		if start >= 0 && i >= start && i < start+length {
			if i == 0 {
				out.WriteString("::")
			} else if i == start {
				out.WriteByte(':')
			}
			continue
		}
		out.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
		if i != 7 {
			out.WriteByte(':')
		}
	}
	return out.String()
}

type StartRequest struct {
	ServiceID   string                     `json:"serviceId"`
	Program     Program                    `json:"program"`
	Runtime     string                     `json:"runtime"`
	Model       ModelSource                `json:"model"`
	IdleSeconds int                        `json:"idleSeconds"`
	Resources   StartResources             `json:"resources"`
	Options     map[string]json.RawMessage `json:"options,omitempty"`

	HubKey string `json:"hubKey,omitempty"`
}

func (request StartRequest) hubModel() *ModelSource {
	if request.Model.Source == "beam-hub" {
		return &request.Model
	}
	if request.Model.Base != nil && request.Model.Base.Source == "beam-hub" {
		return request.Model.Base
	}
	return nil
}

type StartResources struct {
	MemoryMiB int64  `json:"memoryMiB"`
	CPUMillis *int64 `json:"cpuMillis,omitempty"`
}

func ParseStartRequest(data []byte) (StartRequest, error) {
	var request StartRequest
	if err := parsePayload(data, &request); err != nil {
		return StartRequest{}, err
	}
	return request, request.Validate()
}

func (request StartRequest) Validate() error {
	if !serviceIDPattern.MatchString(request.ServiceID) {
		return invalidf("serviceId is invalid")
	}
	program := request.Program
	if !packagePattern.MatchString(program.Package) || !versionPattern.MatchString(program.Version) {
		return invalidf("program package or version (exact x.y.z) is invalid")
	}
	if !sha256Pattern.MatchString(program.ArtifactSHA256) || !artifactURLPattern.MatchString(program.ArtifactURL) || jsLength(program.ArtifactURL) > 4096 {
		return invalidf("program artifactSha256 or artifactUrl is invalid")
	}
	if err := program.Predict.Validate(); err != nil {
		return err
	}
	switch request.Runtime {
	case "container":
		if program.Predict.Runtimes.Container == nil {
			return invalidf("the program has no container runtime")
		}
	case "host":
		if program.Predict.Runtimes.Host == nil {
			return invalidf("the program has no host runtime")
		}
	default:
		return invalidf("runtime must be container or host")
	}
	if err := request.Model.validate(false); err != nil {
		return err
	}
	if request.HubKey != "" && (request.hubModel() == nil || len(request.HubKey) > 4096 ||
		strings.IndexFunc(request.HubKey, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0) {
		return invalidf("hubKey goes with a beam-hub model or base only, as printable ASCII of at most 4096 bytes")
	}
	if !program.Predict.HasFormat(request.Model.Format) {
		return invalidf("model format %q is not one the program declares", request.Model.Format)
	}

	if request.IdleSeconds != 0 && (request.IdleSeconds < 60 || request.IdleSeconds > 86400) {
		return invalidf("idleSeconds must be 0 (no idle stop) or within 60 and 86400")
	}
	if request.Resources.MemoryMiB < 16 || request.Resources.MemoryMiB > 1<<20 {
		return invalidf("resources.memoryMiB is within 16 and %d", 1<<20)
	}
	if cpu := request.Resources.CPUMillis; cpu != nil && (*cpu < 100 || *cpu > 256000) {
		return invalidf("resources.cpuMillis is within 100 and 256000")
	}
	return nil
}

type FileRef struct {
	Kind      string `json:"kind"`
	MediaType string `json:"mediaType,omitempty"`
	Data      string `json:"data,omitempty"`
	Name      string `json:"name,omitempty"`
	Folder    string `json:"folder,omitempty"`
	Path      string `json:"path,omitempty"`
	Dataset   string `json:"dataset,omitempty"`
	Version   *int64 `json:"version,omitempty"`
	Object    string `json:"object,omitempty"`
	keys      map[string]bool

	size int
}

func (ref *FileRef) UnmarshalJSON(data []byte) error {
	type plain FileRef
	var decoded plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*ref = FileRef(decoded)
	ref.keys = objectKeys(data)
	ref.size = compactJSONBytes(data)
	return nil
}

func (ref FileRef) jsonBytes() int {
	if ref.size > 0 {
		return ref.size
	}
	type plain FileRef
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(plain(ref)) != nil {
		return 0
	}
	return compactJSONBytes(buffer.Bytes())
}

func ParseFileRef(data []byte) (FileRef, error) {
	var ref FileRef
	if err := decodeStrict(data, &ref); err != nil {
		return FileRef{}, invalidf("file: %v", err)
	}
	return ref, ref.Validate(true)
}

func (ref FileRef) Validate(inline bool) error {
	keys := ref.keys
	if keys == nil {
		type plain FileRef
		data, _ := json.Marshal(plain(ref))
		keys = objectKeys(data)
	}
	var err error
	switch ref.Kind {
	case "inline":
		if !inline {
			return invalidf("a file by reference is a folder, dataset or object file, never inline")
		}
		if err = checkVariant(keys, []string{"kind", "mediaType", "data"}, []string{"name"}); err == nil {
			switch {
			case !mediaTypePattern.MatchString(ref.MediaType):
				err = errors.New("mediaType is not a concrete media type")
			case len(ref.Data) < 1 || len(ref.Data) > MaxInlineFieldBytes || !base64Pattern.MatchString(ref.Data):
				err = fmt.Errorf("data is base64 of at most %d characters", MaxInlineFieldBytes)
			case keys["name"] && (!safeRelativePathWithin(ref.Name, 255) || strings.Contains(ref.Name, "/")):
				err = errors.New("name is a file name")
			}
		}
	case "folder":
		if err = checkVariant(keys, []string{"kind", "folder", "path"}, nil); err == nil && (!storeNamePattern.MatchString(ref.Folder) || !safeRelativePath(ref.Path)) {
			err = errors.New("folder or path is invalid")
		}
	case "dataset":
		if err = checkVariant(keys, []string{"kind", "dataset"}, []string{"version", "path"}); err == nil {
			switch {
			case !storeNamePattern.MatchString(ref.Dataset):
				err = errors.New("dataset is invalid")
			case ref.Version != nil && *ref.Version < 1:
				err = errors.New("version is at least 1")
			case keys["path"] && !safeRelativePath(ref.Path):
				err = errors.New("path is not a safe relative path")
			}
		}
	case "object":

		if err = checkVariant(keys, []string{"kind", "object"}, []string{"mediaType", "name"}); err == nil {
			switch {
			case !opaqueIDPattern.MatchString(ref.Object):
				err = errors.New("object is invalid")
			case keys["mediaType"] && !mediaTypePattern.MatchString(ref.MediaType):
				err = errors.New("mediaType is not a concrete media type")
			case keys["name"] && (!safeRelativePathWithin(ref.Name, 255) || strings.Contains(ref.Name, "/")):
				err = errors.New("name is a file name")
			}
		}
	default:
		err = fmt.Errorf("kind %q is not inline, folder, dataset or object", ref.Kind)
	}
	if err != nil {
		return invalidf("file: %v", err)
	}
	return nil
}

type CallRequest struct {
	ServiceID string                     `json:"serviceId"`
	RequestID string                     `json:"requestId"`
	Operation string                     `json:"operation"`
	Input     map[string]json.RawMessage `json:"input"`

	Keep *CallKeep `json:"keep,omitempty"`

	OutputUploads map[string]OutputUpload `json:"outputUploads,omitempty"`
}

func ParseCallRequest(data []byte) (CallRequest, error) {
	var request CallRequest
	if err := parsePayload(data, &request); err != nil {
		return CallRequest{}, err
	}
	return request, request.Validate()
}

func (request CallRequest) Validate() error {
	if !serviceIDPattern.MatchString(request.ServiceID) || !requestIDPattern.MatchString(request.RequestID) {
		return invalidf("serviceId or requestId is invalid")
	}
	if !operationNamePattern.MatchString(request.Operation) {
		return invalidf("operation %q is not an operation name", request.Operation)
	}
	if request.Keep != nil && !recordIDPattern.MatchString(request.Keep.RecordID) {
		return invalidf("keep.recordId is invalid")
	}
	if request.Input == nil {
		return invalidf("input is required")
	}
	if err := validateOutputUploads(request.OutputUploads); err != nil {
		return err
	}
	return inlineFieldsFit(request.Input, "input")
}

func inlineFieldsFit(fields map[string]json.RawMessage, name string) error {
	for field, value := range fields {
		if compactJSONBytes(value) > MaxInlineFieldBytes {
			return invalidf("%s field %s exceeds %d bytes", name, field, MaxInlineFieldBytes)
		}
	}
	return nil
}

type JobOutput struct {
	Kind    string `json:"kind"`
	Dataset string `json:"dataset,omitempty"`
	keys    map[string]bool
}

func (output *JobOutput) UnmarshalJSON(data []byte) error {
	type plain JobOutput
	var decoded plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*output = JobOutput(decoded)
	output.keys = objectKeys(data)
	return nil
}

type JobRequest struct {
	ServiceID  string                     `json:"serviceId"`
	JobID      string                     `json:"jobId"`
	Operation  string                     `json:"operation"`
	Inputs     map[string]FileRef         `json:"inputs"`
	Parameters map[string]json.RawMessage `json:"parameters,omitempty"`
	Output     JobOutput                  `json:"output"`
}

func ParseJobRequest(data []byte) (JobRequest, error) {
	var request JobRequest
	if err := parsePayload(data, &request); err != nil {
		return JobRequest{}, err
	}
	return request, request.Validate()
}

func (request JobRequest) Validate() error {
	if !serviceIDPattern.MatchString(request.ServiceID) || !jobIDPattern.MatchString(request.JobID) {
		return invalidf("serviceId or jobId is invalid")
	}
	if !operationNamePattern.MatchString(request.Operation) {
		return invalidf("operation %q is not an operation name", request.Operation)
	}
	if request.Inputs == nil || len(request.Inputs) > 32 {
		return invalidf("inputs lists at most 32 file fields")
	}
	for _, field := range sortedNames(request.Inputs) {
		if !fieldNamePattern.MatchString(field) {
			return invalidf("input field %q is not a field name", field)
		}

		if err := request.Inputs[field].Validate(true); err != nil {
			return err
		}
		if request.Inputs[field].jsonBytes() > MaxInlineFieldBytes {
			return invalidf("input field %s exceeds %d bytes", field, MaxInlineFieldBytes)
		}
	}
	if err := inlineFieldsFit(request.Parameters, "parameters"); err != nil {
		return err
	}
	keys := request.Output.keys
	if keys == nil {
		type plain JobOutput
		data, _ := json.Marshal(plain(request.Output))
		keys = objectKeys(data)
	}
	switch request.Output.Kind {
	case "dataset":
		if err := checkVariant(keys, []string{"kind", "dataset"}, nil); err != nil || !storeNamePattern.MatchString(request.Output.Dataset) {
			return invalidf("a dataset output names its dataset")
		}
	case "object":
		if err := checkVariant(keys, []string{"kind"}, nil); err != nil {
			return invalidf("an object output: %v", err)
		}
	default:
		return invalidf("output kind %q is not dataset or object", request.Output.Kind)
	}
	return nil
}

type MediaAttachRequest struct {
	ServiceID    string      `json:"serviceId"`
	AttachmentID string      `json:"attachmentId"`
	Operation    string      `json:"operation"`
	Source       MediaSource `json:"source"`
	Result       MediaResult `json:"result"`
}

type MediaSource struct {
	RoomID    string `json:"roomId"`
	ChannelID string `json:"channelId"`
	StreamID  string `json:"streamId"`
}

type MediaResult struct {
	ChannelID string `json:"channelId"`
}

func ParseMediaAttachRequest(data []byte) (MediaAttachRequest, error) {
	var request MediaAttachRequest
	if err := parsePayload(data, &request); err != nil {
		return MediaAttachRequest{}, err
	}
	return request, request.Validate()
}

func (request MediaAttachRequest) Validate() error {
	if !serviceIDPattern.MatchString(request.ServiceID) || !attachmentIDPattern.MatchString(request.AttachmentID) {
		return invalidf("serviceId or attachmentId is invalid")
	}
	if !operationNamePattern.MatchString(request.Operation) {
		return invalidf("operation %q is not an operation name", request.Operation)
	}
	for _, id := range []string{request.Source.RoomID, request.Source.ChannelID, request.Source.StreamID, request.Result.ChannelID} {
		if !opaqueIDPattern.MatchString(id) {
			return invalidf("room, channel or stream id %q is invalid", id)
		}
	}
	return nil
}

type MediaDetachRequest struct {
	ServiceID    string `json:"serviceId"`
	AttachmentID string `json:"attachmentId"`
}

func ParseMediaDetachRequest(data []byte) (MediaDetachRequest, error) {
	var request MediaDetachRequest
	if err := parsePayload(data, &request); err != nil {
		return MediaDetachRequest{}, err
	}
	if !serviceIDPattern.MatchString(request.ServiceID) || !attachmentIDPattern.MatchString(request.AttachmentID) {
		return MediaDetachRequest{}, invalidf("serviceId or attachmentId is invalid")
	}
	return request, nil
}

type CancelRequest struct {
	ServiceID string `json:"serviceId"`
	RequestID string `json:"requestId,omitempty"`
	JobID     string `json:"jobId,omitempty"`
}

func ParseCancelRequest(data []byte) (CancelRequest, error) {
	var request CancelRequest
	if err := parsePayload(data, &request); err != nil {
		return CancelRequest{}, err
	}
	if !serviceIDPattern.MatchString(request.ServiceID) {
		return CancelRequest{}, invalidf("serviceId is invalid")
	}
	switch {
	case request.RequestID != "" && request.JobID == "" && requestIDPattern.MatchString(request.RequestID):
	case request.JobID != "" && request.RequestID == "" && jobIDPattern.MatchString(request.JobID):
	default:
		return CancelRequest{}, invalidf("serve.cancel names one requestId or one jobId")
	}
	return request, nil
}

type StopRequest struct {
	ServiceID string `json:"serviceId"`
}

func ParseStopRequest(data []byte) (StopRequest, error) {
	var request StopRequest
	if err := parsePayload(data, &request); err != nil {
		return StopRequest{}, err
	}
	if !serviceIDPattern.MatchString(request.ServiceID) {
		return StopRequest{}, invalidf("serviceId is invalid")
	}
	return request, nil
}

type StatusRequest struct {
	ServiceID string `json:"serviceId,omitempty"`
}

func ParseStatusRequest(data []byte) (StatusRequest, error) {
	var request StatusRequest
	if err := parsePayload(data, &request); err != nil {
		return StatusRequest{}, err
	}
	if request.ServiceID != "" && !serviceIDPattern.MatchString(request.ServiceID) {
		return StatusRequest{}, invalidf("serviceId is invalid")
	}
	return request, nil
}

func parsePayload(data []byte, into any) error {
	if compactJSONBytes(data) > MaxControlFrameBytes {
		return invalidf("the payload exceeds %d bytes", MaxControlFrameBytes)
	}
	if err := decodeStrict(data, into); err != nil {
		return invalidf("invalid payload: %v", err)
	}
	return nil
}

type CallProgress struct {
	RequestID string `json:"requestId"`
	Seq       int    `json:"seq"`
	Field     string `json:"field,omitempty"`
	Delta     string `json:"delta"`
}

func (progress CallProgress) Validate() error {
	if !requestIDPattern.MatchString(progress.RequestID) || progress.Seq < 1 {
		return invalidf("requestId or seq is invalid")
	}
	if progress.Field != "" && !fieldNamePattern.MatchString(progress.Field) {
		return invalidf("field %q is not a field name", progress.Field)
	}
	if len(progress.Delta) < 1 || len(progress.Delta) > MaxDeltaBytes {
		return invalidf("a delta is 1 to %d bytes", MaxDeltaBytes)
	}
	return nil
}

type CallResult struct {
	RequestID  string                     `json:"requestId"`
	Output     map[string]json.RawMessage `json:"output"`
	DurationMS int64                      `json:"durationMs"`
	Usage      map[string]json.RawMessage `json:"usage,omitempty"`
}

func (result CallResult) Validate() error {
	if !requestIDPattern.MatchString(result.RequestID) || result.DurationMS < 0 || result.Output == nil {
		return invalidf("requestId, output or durationMs is invalid")
	}
	return inlineFieldsFit(result.Output, "output")
}

type JobProgress struct {
	JobID    string   `json:"jobId"`
	Seq      int      `json:"seq"`
	Fraction *float64 `json:"fraction,omitempty"`
	Done     *int64   `json:"done,omitempty"`
	Total    *int64   `json:"total,omitempty"`
	Message  string   `json:"message,omitempty"`

	Preview *JobPreview `json:"preview,omitempty"`
}

func (progress JobProgress) Validate() error {
	if !jobIDPattern.MatchString(progress.JobID) || progress.Seq < 1 {
		return invalidf("jobId or seq is invalid")
	}
	return checkJobProgress(progress.Fraction, progress.Done, progress.Total, progress.Message, progress.Preview)
}

func checkJobProgress(fraction *float64, done, total *int64, message string, preview *JobPreview) error {
	if preview != nil {
		if err := preview.validate(); err != nil {
			return invalidf("%v", err)
		}
	}
	if fraction != nil && (*fraction < 0 || *fraction > 1) {
		return invalidf("fraction is within 0 and 1")
	}
	if (done != nil && *done < 0) || (total != nil && *total < 0) {
		return invalidf("done and total are at least 0")
	}
	if jsLength(message) > 2000 {
		return invalidf("a message is at most 2000 characters")
	}
	return nil
}

type JobResult struct {
	JobID      string             `json:"jobId"`
	Outputs    map[string]FileRef `json:"outputs"`
	DurationMS int64              `json:"durationMs"`
}

func (result JobResult) Validate() error {
	if !jobIDPattern.MatchString(result.JobID) || result.DurationMS < 0 || result.Outputs == nil {
		return invalidf("jobId, outputs or durationMs is invalid")
	}
	for _, field := range sortedNames(result.Outputs) {
		if !fieldNamePattern.MatchString(field) {
			return invalidf("output field %q is not a field name", field)
		}
		if err := result.Outputs[field].Validate(false); err != nil {
			return err
		}
	}
	return nil
}

var VectorKinds = []string{"manifest", OperationStart, OperationCall, OperationJob, OperationMediaAttach, OperationMediaDetach,
	OperationCancel, OperationStop, OperationStatus, OperationRecordRead, OperationRecordDelete, "serve.file", "serve.call.progress", "serve.call.result",
	"serve.record.read.result", "serve.record.delete.result",
	"serve.job.progress", "serve.job.result", "serve.media.progress", "serve.media.result", "program.frame", "program.chunk",
	"serve-media.record"}

type ChunkVector struct {
	Operation Operation       `json:"operation"`
	Frame     json.RawMessage `json:"frame"`
}

func ParseVector(kind string, data []byte) error {
	parse := func(into interface{ Validate() error }) error {
		if err := parsePayload(data, into); err != nil {
			return err
		}
		return into.Validate()
	}
	switch kind {
	case "manifest":
		_, err := ParseManifest(data)
		return err
	case OperationStart:
		_, err := ParseStartRequest(data)
		return err
	case OperationCall:
		_, err := ParseCallRequest(data)
		return err
	case OperationJob:
		_, err := ParseJobRequest(data)
		return err
	case OperationMediaAttach:
		_, err := ParseMediaAttachRequest(data)
		return err
	case OperationMediaDetach:
		_, err := ParseMediaDetachRequest(data)
		return err
	case OperationCancel:
		_, err := ParseCancelRequest(data)
		return err
	case OperationStop:
		_, err := ParseStopRequest(data)
		return err
	case OperationStatus:
		_, err := ParseStatusRequest(data)
		return err
	case OperationRecordRead:
		_, err := ParseRecordReadRequest(data)
		return err
	case OperationRecordDelete:
		_, err := ParseRecordDeleteRequest(data)
		return err
	case "serve.record.read.result":
		return parse(&RecordReadResult{})
	case "serve.record.delete.result":
		return parse(&RecordDeleteResult{})
	case "serve.file":
		_, err := ParseFileRef(data)
		return err
	case "serve.call.progress":
		return parse(&CallProgress{})
	case "serve.call.result":
		return parse(&CallResult{})
	case "serve.job.progress":
		return parse(&JobProgress{})
	case "serve.job.result":
		return parse(&JobResult{})
	case "serve.media.progress":
		return parse(&MediaProgress{})
	case "serve.media.result":
		return parse(&MediaAttachResult{})
	case "program.frame":
		_, err := ParseProgramFrame(data)
		return err
	case "program.chunk":
		var vector ChunkVector
		if err := parsePayload(data, &vector); err != nil {
			return err
		}
		if err := vector.Operation.validate("vector"); err != nil {
			return err
		}
		frame, err := ParseProgramFrame(vector.Frame)
		if err != nil {
			return err
		}
		chunk, ok := frame.(*ChunkFrame)
		if !ok {
			return invalidf("the frame is not a chunk")
		}
		if vector.Operation.Mode != ModeStream {
			return invalidf("operation vector is not a stream operation")
		}
		fields, primary := StreamFields(vector.Operation.Output)
		_, err = ChunkField(fields, primary, chunk)
		return err
	case "serve-media.record":
		_, err := ParseMediaLinkRecordJSON(data)
		return err
	}
	return fmt.Errorf("unknown vector kind %q", kind)
}
