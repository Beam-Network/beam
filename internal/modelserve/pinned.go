package modelserve

import "context"

type PinnedModel struct {
	Hub      Hub
	Repo     string
	Revision string
	Files    []ModelFile
}

func (model PinnedModel) Bytes() int64 {
	total := int64(0)
	for _, file := range model.Files {
		total += file.Size
	}
	return total
}

func (m *Manager) FetchPinned(ctx context.Context, model PinnedModel, progress Progress) (string, error) {
	if m == nil || m.hf == nil {
		return "", failf(CodeModelUnavailable, false, "this agent keeps no model cache")
	}
	if len(model.Files) == 0 {
		return "", failf(CodeInputInvalid, false, "a pinned model names its files")
	}
	for _, file := range model.Files {
		if !sha256Pattern.MatchString(file.SHA256) {
			return "", failf(CodeInputInvalid, false, "model file %q has no sha256", file.Path)
		}
	}
	return m.hf.Download(ctx, model.Hub, model.Repo, model.Revision, model.Files, progress)
}
