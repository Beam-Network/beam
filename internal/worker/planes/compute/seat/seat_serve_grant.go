package seat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
)

const maxHubGrantBytes = 4096

func (s *seatServe) grantRefusal(grant *string) *modelserve.Error {
	invalid := func(message string) *modelserve.Error {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: message}
	}
	switch {
	case s.serve.Granted() && grant == nil:
		return invalid("this seat's model is read with a Hub grant: serve.start carries hubGrant")
	case !s.serve.Granted() && grant != nil:
		return invalid("this seat's model is read anonymously: serve.start carries no hubGrant")
	case grant == nil:
		return nil
	case len(*grant) == 0 || len(*grant) > maxHubGrantBytes ||
		strings.IndexFunc(*grant, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0:
		return invalid("hubGrant is printable ASCII of 1 to 4096 bytes")
	}
	return nil
}

func (s *seatServe) prepareGranted(ctx context.Context, payload json.RawMessage, progress func(map[string]any) error) *modelserve.Error {
	var start struct {
		HubKey string `json:"hubKey"`
	}
	if err := json.Unmarshal(payload, &start); err != nil || start.HubKey == "" {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: "this seat's model is read with a Hub grant"}
	}
	model := servedModelSource(s.serve.Model)
	sources := []modelserve.ModelSource{model}
	if model.Base != nil {
		sources = append(sources, *model.Base)
	}
	cache := s.host.modelCache(s.scratch)
	report := func(value map[string]any) { _ = progress(value) }
	for _, source := range sources {
		access := modelcache.Access{}
		if source.Source == "beam-hub" {
			access.HubKey = start.HubKey
		}
		if _, err := s.host.prepareModel(ctx, cache, s.manager.HuggingFace(), source, access, report); err != nil {
			return grantedPrepareError(err)
		}
	}
	go cache.Evict(context.WithoutCancel(s.ctx))
	return nil
}

func grantedPrepareError(err error) *modelserve.Error {
	var coded *modelserve.Error
	if errors.As(err, &coded) {
		return coded
	}
	return &modelserve.Error{Code: modelserve.CodeHFDownloadFailed, Retryable: true, Message: "prepare the model: " + err.Error()}
}
