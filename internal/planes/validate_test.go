package planes

import (
	"errors"
	"strings"
	"testing"
)

func TestTransitions(t *testing.T) {
	allowed := map[[2]State]bool{
		{StateDisabled, StateStarting}:    true,
		{StateStarting, StateReady}:       true,
		{StateStarting, StateDraining}:    true,
		{StateStarting, StateCrashed}:     true,
		{StateStarting, StateDisabled}:    true,
		{StateReady, StateDraining}:       true,
		{StateReady, StateCrashed}:        true,
		{StateReady, StateDisabled}:       true,
		{StateDraining, StateDisabled}:    true,
		{StateCrashed, StateStarting}:     true,
		{StateCrashed, StateQuarantined}:  true,
		{StateCrashed, StateDisabled}:     true,
		{StateCrashed, StateDraining}:     true,
		{StateQuarantined, StateStarting}: true,
		{StateQuarantined, StateDisabled}: true,
	}
	for _, from := range States() {
		if !from.Valid() {
			t.Fatalf("%s is not valid", from)
		}
		for _, to := range States() {
			if got := CanTransition(from, to); got != allowed[[2]State{from, to}] {
				t.Errorf("%s -> %s allowed=%t", from, to, got)
			}
		}
	}
	if State("paused").Valid() || CanTransition("paused", StateStarting) {
		t.Fatal("an unknown state is valid")
	}
}

func TestDescriptorCheck(t *testing.T) {
	good := Descriptor{Name: "media", Capabilities: []string{"room.media"},
		Requirements: []Requirement{Require("--media-addr", true, "")},
		Listeners:    []Listener{{Name: "media-https", Network: "tcp", Address: ":8443"}}, DependsOn: []string{"rooms"}}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	bad := Descriptor{Name: "Media", Capabilities: []string{"a", "a", " "},
		Requirements: []Requirement{{Check: func() error { return nil }}},
		Listeners:    []Listener{{Name: "x", Network: "sctp", Address: "nope"}}, DependsOn: []string{"Media", "rooms", "rooms"}}
	err := bad.Check()
	if err == nil {
		t.Fatal("a malformed descriptor passed")
	}
	for _, want := range []string{"name", "listed twice", "empty capability", "without a name", "sctp", "nope", "itself", "rooms twice"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestValidateReportsEveryFailure(t *testing.T) {
	descriptors := []Descriptor{
		{Name: "transfer", Capabilities: []string{"transfer.multipart"},
			Listeners: []Listener{{Name: "direct", Network: "tcp", Address: "0.0.0.0:7443"}}},
		{Name: "rooms", Capabilities: []string{"room.message", "transfer.multipart"},
			Listeners: []Listener{{Name: "room", Network: "tcp4", Address: "127.0.0.1:7443"}},
			Requirements: []Requirement{
				Require("--room-message-addr", false, "--room-message-addr is not set"),
				{Name: "no check"},
				{Name: "panics", Check: func() error { panic("boom") }},
				{Name: "holds", Check: func() error { return nil }},
			}},
		{Name: "compute", DependsOn: []string{"tunnels", "ghost"}},
		{Name: "tunnels"},
		{Name: "a", DependsOn: []string{"b"}},
		{Name: "b", DependsOn: []string{"a"}},
		{Name: "media", Listeners: []Listener{{Name: "udp", Network: "udp", Address: ":7443"}}},
		{Name: "transfer"},
	}
	err := Validate(descriptors, []string{"transfer", "rooms", "compute", "a", "b", "media", "nobody", "rooms"})
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("got %v", err)
	}
	want := []struct {
		plane  string
		kind   FailureKind
		reason string
	}{
		{"transfer", FailureDescriptor, "share this name"},
		{"rooms", FailureRequirement, "--room-message-addr is not set"},
		{"rooms", FailureRequirement, "no check: no check defined"},
		{"rooms", FailureRequirement, "panics: check panicked: boom"},
		{"compute", FailureDependency, "tunnels, which is not enabled"},
		{"compute", FailureDependency, "ghost, which does not exist"},
		{"nobody", FailureUnknown, "no plane"},
		{"a", FailureDependency, "dependency cycle a -> b -> a"},
		{"rooms", FailureListener, "collides with listener direct (tcp 0.0.0.0:7443) of plane transfer"},
		{"rooms", FailureCapability, "transfer.multipart is also provided by plane transfer"},
	}
	if len(validation.Failures) != len(want) {
		t.Fatalf("got %d failures, want %d: %v", len(validation.Failures), len(want), err)
	}
	for index, expected := range want {
		got := validation.Failures[index]
		if got.Plane != expected.plane || got.Kind != expected.kind || !strings.Contains(got.Reason, expected.reason) {
			t.Errorf("failure %d: got %v, want plane %s %s %q", index, got, expected.plane, expected.kind, expected.reason)
		}
	}
	if !strings.Contains(err.Error(), "10 plane check(s) failed") {
		t.Fatalf("message: %v", err)
	}

	if err := Validate(descriptors[2:4], []string{"tunnels"}); err != nil {
		t.Fatal(err)
	}
}

func TestListenersConflict(t *testing.T) {
	for _, test := range []struct {
		a, b Listener
		want bool
	}{
		{Listener{Network: "tcp", Address: ":80"}, Listener{Network: "tcp6", Address: "[::1]:80"}, true},
		{Listener{Network: "tcp", Address: "10.0.0.1:80"}, Listener{Network: "tcp", Address: "10.0.0.2:80"}, false},
		{Listener{Network: "tcp", Address: "10.0.0.1:80"}, Listener{Network: "tcp", Address: "10.0.0.1:80"}, true},
		{Listener{Network: "tcp", Address: ":80"}, Listener{Network: "udp", Address: ":80"}, false},
		{Listener{Network: "tcp", Address: ":0"}, Listener{Network: "tcp", Address: ":0"}, false},
		{Listener{Network: "tcp", Address: ""}, Listener{Network: "tcp", Address: ":80"}, false},
	} {
		if got := listenersConflict(test.a, test.b); got != test.want {
			t.Errorf("%v / %v: got %t", test.a, test.b, got)
		}
	}
}
