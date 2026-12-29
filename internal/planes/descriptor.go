package planes

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
)

type Descriptor struct {
	Name string

	Capabilities []string

	Requirements []Requirement

	Listeners []Listener

	DependsOn []string
}

type Requirement struct {
	Name  string
	Check func() error
}

func Require(name string, ok bool, reason string) Requirement {
	return Requirement{Name: name, Check: func() error {
		if ok {
			return nil
		}
		return errors.New(reason)
	}}
}

type Listener struct {
	Name string

	Network string

	Address string
}

var nameRule = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func (d Descriptor) Check() error {
	var problems []string
	if !nameRule.MatchString(d.Name) {
		problems = append(problems, fmt.Sprintf("name %q must be lowercase letters, digits and hyphens", d.Name))
	}
	seen := map[string]bool{}
	for _, capability := range d.Capabilities {
		switch {
		case strings.TrimSpace(capability) == "":
			problems = append(problems, "an empty capability")
		case seen[capability]:
			problems = append(problems, fmt.Sprintf("capability %s listed twice", capability))
		}
		seen[capability] = true
	}
	for _, requirement := range d.Requirements {
		if strings.TrimSpace(requirement.Name) == "" {
			problems = append(problems, "a requirement without a name")
		}
	}
	for _, listener := range d.Listeners {
		if _, err := listenerFamily(listener.Network); err != nil {
			problems = append(problems, fmt.Sprintf("listener %s: %v", listener.Name, err))
		}
		if listener.Address != "" {
			if _, _, err := net.SplitHostPort(listener.Address); err != nil {
				problems = append(problems, fmt.Sprintf("listener %s: address %q: %v", listener.Name, listener.Address, err))
			}
		}
	}
	dependencies := map[string]bool{}
	for _, dependency := range d.DependsOn {
		switch {
		case dependency == d.Name:
			problems = append(problems, "depends on itself")
		case dependencies[dependency]:
			problems = append(problems, fmt.Sprintf("depends on %s twice", dependency))
		}
		dependencies[dependency] = true
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

func (d Descriptor) checkRequirements() []Failure {
	var failures []Failure
	for _, requirement := range d.Requirements {
		if err := runCheck(requirement); err != nil {
			failures = append(failures, Failure{Plane: d.Name, Kind: FailureRequirement,
				Reason: fmt.Sprintf("%s: %v", requirement.Name, err)})
		}
	}
	return failures
}

func runCheck(requirement Requirement) (err error) {
	if requirement.Check == nil {
		return errors.New("no check defined")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("check panicked: %v", recovered)
		}
	}()
	return requirement.Check()
}

func listenerFamily(network string) (string, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
		return "tcp", nil
	case "udp", "udp4", "udp6":
		return "udp", nil
	}
	return "", fmt.Errorf("network %q is not tcp or udp", network)
}

func listenersConflict(a, b Listener) bool {
	familyA, errA := listenerFamily(a.Network)
	familyB, errB := listenerFamily(b.Network)
	if errA != nil || errB != nil || familyA != familyB || a.Address == "" || b.Address == "" {
		return false
	}
	hostA, portA, errA := net.SplitHostPort(a.Address)
	hostB, portB, errB := net.SplitHostPort(b.Address)
	if errA != nil || errB != nil || portA != portB || portA == "0" {
		return false
	}
	return hostA == hostB || wildcardHost(hostA) || wildcardHost(hostB)
}

func wildcardHost(host string) bool {
	return host == "" || host == "0.0.0.0" || host == "::"
}
