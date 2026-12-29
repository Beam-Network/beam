package planes

import "fmt"

type State string

const (
	StateDisabled State = "disabled"

	StateStarting State = "starting"

	StateReady State = "ready"

	StateDraining State = "draining"

	StateCrashed State = "crashed"

	StateQuarantined State = "quarantined"
)

func States() []State {
	return []State{StateDisabled, StateStarting, StateReady, StateDraining, StateCrashed, StateQuarantined}
}

var transitions = map[State][]State{
	StateDisabled:    {StateStarting},
	StateStarting:    {StateReady, StateDraining, StateCrashed, StateDisabled},
	StateReady:       {StateDraining, StateCrashed, StateDisabled},
	StateDraining:    {StateDisabled},
	StateCrashed:     {StateStarting, StateQuarantined, StateDisabled, StateDraining},
	StateQuarantined: {StateStarting, StateDisabled},
}

func (s State) Valid() bool {
	_, ok := transitions[s]
	return ok
}

func (s State) Running() bool {
	switch s {
	case StateStarting, StateReady, StateDraining, StateCrashed:
		return true
	}
	return false
}

func CanTransition(from, to State) bool {
	for _, next := range transitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

type TransitionError struct {
	Plane    string
	From, To State
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("plane %s: transition %s -> %s is not allowed", e.Plane, e.From, e.To)
}
