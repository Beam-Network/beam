package seat

import (
	"reflect"
	"testing"

	"github.com/Beam-Network/beam/internal/modelserve"
)

func TestServeContainerUserIsTheSandboxNobody(t *testing.T) {
	if got := serveContainerUser(false); got != nil {
		t.Fatalf("serveContainerUser(false) = %+v, want none", got)
	}
	want := &modelserve.ContainerUser{UID: 65532, GID: 65532}
	if got := serveContainerUser(true); !reflect.DeepEqual(got, want) {
		t.Fatalf("serveContainerUser(true) = %+v, want %+v", got, want)
	}
}
