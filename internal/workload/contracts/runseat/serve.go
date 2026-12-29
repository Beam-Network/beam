package runseat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

const ServeMountPath = "serve-sessions"

type Serve struct {
	Slot          string                 `json:"slot"`
	Model         runcontrol.ServedModel `json:"model"`
	Options       json.RawMessage        `json:"options,omitempty"`
	PredictSHA256 string                 `json:"predict_sha256"`
	Ticket        runcontrol.ServeTicket `json:"ticket"`

	Shard *runcontrol.OfferShard `json:"shard,omitempty"`

	Head bool `json:"head,omitempty"`

	HubAccess string `json:"hub_access,omitempty"`

	ImagePullRegistries []string `json:"image_pull_registries,omitempty"`

	HubOrigins []string `json:"hub_origins,omitempty"`
}

func HubOriginAllowed(origins []string, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	for _, origin := range origins {
		if strings.TrimRight(strings.ToLower(strings.TrimSpace(origin)), "/") == endpoint {
			return true
		}
	}
	return false
}

func hubSources(model runcontrol.ServedModel) []runcontrol.ServedModel {
	var sources []runcontrol.ServedModel
	if model.Source == "beam-hub" {
		sources = append(sources, model)
	}
	if model.Base != nil && model.Base.Source == "beam-hub" {
		sources = append(sources, *model.Base)
	}
	return sources
}

func ForbiddenHubOrigin(origins []string, model runcontrol.ServedModel) string {
	for _, source := range hubSources(model) {
		if !HubOriginAllowed(origins, source.Endpoint) {
			if source.Endpoint == "" {
				return "(none)"
			}
			return source.Endpoint
		}
	}
	return ""
}

func (serve Serve) Granted() bool { return serve.HubAccess == runcontrol.ServeHubAccessGrant }

func (serve Serve) ModelName() string {
	if serve.Granted() {
		return PrivateModelName(serve.Model)
	}
	return serve.Model.Repo + "@" + serve.Model.Revision
}

func PrivateModelName(model runcontrol.ServedModel) string {
	source := model
	if model.Source != "beam-hub" && model.Base != nil {
		source = *model.Base
	}
	digest := sha256.Sum256([]byte(source.Source + "\n" + strings.TrimRight(strings.ToLower(source.Endpoint), "/") + "\n" + source.Repo))
	return "a private model (" + hex.EncodeToString(digest[:4]) + ")"
}

func pinnedModel(model runcontrol.ServedModel) bool {
	return (model.Source == "huggingface" || model.Source == "beam-hub") && model.Repo != "" && model.Revision != "" && len(model.Files) > 0
}

var serveTicketDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (serve Serve) Validate(slots []SlotAction) error {
	if len(slots) != 1 || slots[0].Slot != serve.Slot {
		return errors.New("a serve seat runs one slot, its serve slot")
	}
	if !serveTicketDigest.MatchString(serve.PredictSHA256) || !serveTicketDigest.MatchString(serve.Ticket.SHA256) {
		return errors.New("a serve seat needs its predict digest and its ticket digest")
	}
	if _, err := time.Parse(time.RFC3339Nano, serve.Ticket.ExpiresAt); err != nil {
		return errors.New("a serve seat's ticket needs its expiry")
	}
	if !pinnedModel(serve.Model) {
		return errors.New("a serve seat loads a pinned Hugging Face or Beam Hub model")
	}
	if base := serve.Model.Base; base != nil {

		if base.Base != nil || !pinnedModel(*base) {
			return errors.New("a serve seat's base is a pinned Hugging Face or Beam Hub model without a base")
		}
		if serve.Model.Source == "beam-hub" && base.Source == "beam-hub" && base.Endpoint != serve.Model.Endpoint {
			return errors.New("a Beam Hub adapter's Beam Hub base is on its Hub")
		}
	}

	if origin := ForbiddenHubOrigin(serve.HubOrigins, serve.Model); origin != "" {
		return fmt.Errorf("%s the Beam Hub %q is not one this orchestrator allows (--serve-hub-origins)", PolicyRefused, origin)
	}
	for _, source := range hubSources(serve.Model) {
		for _, file := range source.Files {
			if !serveTicketDigest.MatchString(file.SHA256) {
				return fmt.Errorf("the Beam Hub file %q has no sha256", file.Path)
			}
		}
	}
	if serve.Head && serve.Shard != nil {
		return errors.New("a serve seat's head carries no shard")
	}
	switch serve.HubAccess {
	case "":
	case runcontrol.ServeHubAccessGrant:

		if len(hubSources(serve.Model)) == 0 {
			return errors.New("serve_invalid: a serve grant reads Beam Hub files: the model or its base is a Beam Hub model")
		}
		if serve.Shard != nil || serve.Head {
			return errors.New("serve_invalid: a model read with a serve grant is served whole: no shard and no head")
		}
	default:
		return fmt.Errorf("serve_invalid: unknown serve hub_access %q", serve.HubAccess)
	}
	if shard := serve.Shard; shard != nil && (shard.Shard < 0 || shard.Range[0] < 0 || shard.Range[0] >= shard.Range[1]) {
		return errors.New("a serve seat's shard has its index and a range [a, b) with a < b")
	}
	if shard := serve.Shard; shard != nil && (shard.KVBytes < 0 || shard.KVBytes > shard.Bytes) {
		return errors.New("a serve seat's shard KV bytes are part of its bytes")
	}
	return nil
}

type ServeMount struct {
	SeatID       string    `json:"seat_id"`
	AttemptID    string    `json:"attempt_id"`
	Socket       string    `json:"socket"`
	TicketSHA256 string    `json:"ticket_sha256"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type ServeMountReply struct {
	BaseURL              string    `json:"base_url"`
	TLSCertificateSHA256 string    `json:"tls_certificate_sha256"`
	ExpiresAt            time.Time `json:"expires_at"`
}

func ServeSocketDirectory(scratchRoot string) string {
	return filepath.Join(scratchRoot, "serve-sockets")
}

func (mount ServeMount) Validate(scratchRoot string, now time.Time) error {
	if mount.SeatID == "" || mount.AttemptID == "" || strings.ContainsAny(mount.SeatID, "/\\") {
		return errors.New("a serve mount names its seat and attempt")
	}
	if !serveTicketDigest.MatchString(mount.TicketSHA256) {
		return errors.New("a serve mount names its ticket's digest")
	}
	if !mount.ExpiresAt.After(now) || mount.ExpiresAt.After(now.Add(24*time.Hour)) {
		return errors.New("a serve mount expires within 24 hours")
	}
	directory := ServeSocketDirectory(scratchRoot)
	if !filepath.IsAbs(mount.Socket) || filepath.Clean(mount.Socket) != mount.Socket || filepath.Dir(mount.Socket) != directory {
		return errors.New("a serve mount's socket is in the Worker's serve socket directory")
	}
	return nil
}
