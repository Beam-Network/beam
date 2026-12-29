package planes

import (
	"fmt"
	"slices"
	"strings"
)

type FailureKind string

const (
	FailureDescriptor FailureKind = "descriptor"

	FailureUnknown FailureKind = "unknown"

	FailureRequirement FailureKind = "requirement"

	FailureDependency FailureKind = "dependency"

	FailureListener FailureKind = "listener"

	FailureCapability FailureKind = "capability"
)

type Failure struct {
	Plane  string
	Kind   FailureKind
	Reason string
}

func (f Failure) String() string {
	return fmt.Sprintf("plane %s: %s: %s", f.Plane, f.Kind, f.Reason)
}

type ValidationError struct {
	Failures []Failure
}

func (e *ValidationError) Error() string {
	lines := make([]string, 0, len(e.Failures))
	for _, failure := range e.Failures {
		lines = append(lines, failure.String())
	}
	return fmt.Sprintf("%d plane check(s) failed: %s", len(e.Failures), strings.Join(lines, "; "))
}

func Validate(descriptors []Descriptor, enabled []string) error {
	var failures []Failure
	known := map[string]Descriptor{}
	for _, descriptor := range descriptors {
		if _, duplicate := known[descriptor.Name]; duplicate {
			failures = append(failures, Failure{Plane: descriptor.Name, Kind: FailureDescriptor, Reason: "two planes share this name"})
			continue
		}
		known[descriptor.Name] = descriptor
	}
	active := map[string]bool{}
	var order []string
	for _, name := range enabled {
		if active[name] {
			continue
		}
		active[name] = true
		order = append(order, name)
	}
	for _, name := range order {
		descriptor, ok := known[name]
		if !ok {
			failures = append(failures, Failure{Plane: name, Kind: FailureUnknown, Reason: "no plane has this name"})
			continue
		}
		failures = append(failures, checkPlane(descriptor, func(dependency string) (bool, bool) {
			_, exists := known[dependency]
			return exists, active[dependency]
		})...)
	}
	failures = append(failures, checkCycles(known, order)...)
	failures = append(failures, checkShared(known, order)...)
	if len(failures) == 0 {
		return nil
	}
	return &ValidationError{Failures: failures}
}

func checkPlane(descriptor Descriptor, dependency func(string) (exists, enabled bool)) []Failure {
	var failures []Failure
	if err := descriptor.Check(); err != nil {
		failures = append(failures, Failure{Plane: descriptor.Name, Kind: FailureDescriptor, Reason: err.Error()})
	}
	failures = append(failures, descriptor.checkRequirements()...)
	for _, name := range descriptor.DependsOn {
		if name == descriptor.Name {
			continue
		}
		exists, enabled := dependency(name)
		switch {
		case !exists:
			failures = append(failures, Failure{Plane: descriptor.Name, Kind: FailureDependency,
				Reason: fmt.Sprintf("depends on plane %s, which does not exist", name)})
		case !enabled:
			failures = append(failures, Failure{Plane: descriptor.Name, Kind: FailureDependency,
				Reason: fmt.Sprintf("depends on plane %s, which is not enabled", name)})
		}
	}
	return failures
}

func checkCycles(known map[string]Descriptor, enabled []string) []Failure {
	var failures []Failure
	const (
		unvisited = iota
		visiting
		done
	)
	marks := map[string]int{}
	var stack []string
	var visit func(name string)
	visit = func(name string) {
		marks[name] = visiting
		stack = append(stack, name)
		for _, next := range known[name].DependsOn {
			if _, ok := known[next]; !ok || next == name {
				continue
			}
			switch marks[next] {
			case unvisited:
				visit(next)
			case visiting:
				start := slices.Index(stack, next)
				cycle := append(slices.Clone(stack[start:]), next)
				failures = append(failures, Failure{Plane: next, Kind: FailureDependency,
					Reason: "dependency cycle " + strings.Join(cycle, " -> ")})
			}
		}
		stack = stack[:len(stack)-1]
		marks[name] = done
	}
	for _, name := range enabled {
		if _, ok := known[name]; ok && marks[name] == unvisited {
			visit(name)
		}
	}
	return failures
}

func checkShared(known map[string]Descriptor, enabled []string) []Failure {
	var failures []Failure
	type owned struct {
		plane    string
		listener Listener
	}
	var listeners []owned
	capabilities := map[string]string{}
	for _, name := range enabled {
		descriptor, ok := known[name]
		if !ok {
			continue
		}
		for _, listener := range descriptor.Listeners {
			for _, other := range listeners {
				if listenersConflict(listener, other.listener) {
					failures = append(failures, Failure{Plane: name, Kind: FailureListener,
						Reason: fmt.Sprintf("listener %s (%s %s) collides with listener %s (%s %s) of plane %s",
							listener.Name, listener.Network, listener.Address, other.listener.Name,
							other.listener.Network, other.listener.Address, other.plane)})
				}
			}
			listeners = append(listeners, owned{plane: name, listener: listener})
		}
		for _, capability := range descriptor.Capabilities {
			if owner, taken := capabilities[capability]; taken && owner != name {
				failures = append(failures, Failure{Plane: name, Kind: FailureCapability,
					Reason: fmt.Sprintf("capability %s is also provided by plane %s", capability, owner)})
				continue
			}
			capabilities[capability] = name
		}
	}
	return failures
}
