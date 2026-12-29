package session

import (
	"context"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

type Plane interface {
	Routes() []Route

	Handle(ctx context.Context, messageType string, payload []byte) error

	Capabilities(family ControlFamily) []string

	Open(ctx context.Context, control *Control) (stop func())
}

type Starter interface {
	Start() (stop func())
}

type Route struct {
	Type string

	Family ControlFamily

	Kinds []domain.Kind

	Offer bool

	Relay bool

	Queued bool

	Refuse func(payload []byte)
}

func (route Route) takes(kind domain.Kind) bool {
	for _, taken := range route.Kinds {
		if taken == kind {
			return true
		}
	}
	return false
}
