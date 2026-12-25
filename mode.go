package sim

import (
	"errors"
	"fmt"
	"time"
)

// Mode decides how time passes: [TurnBased] or [Dynamic].
type Mode interface {
	validate() error
	String() string
}

// Missing decides what the world sees when a participant has no action to
// apply.
type Missing int

const (
	// MissingDefault is Forfeit for TurnBased and NoOp for Dynamic.
	MissingDefault Missing = iota
	// NoOp leaves the participant out of Step.Actions.
	NoOp
	// RepeatLast applies the participant's last accepted action again, if
	// the world still allows it, and is NoOp otherwise.
	RepeatLast
	// Forfeit ends the attempt. Turn-based only.
	Forfeit
)

func (m Missing) String() string {
	switch m {
	case NoOp:
		return "no-op"
	case RepeatLast:
		return "repeat-last"
	case Forfeit:
		return "forfeit"
	}
	return "default"
}

// TurnBased makes the world wait for the participants in Status.Due. When
// several are due they decide at the same time, and none sees another's
// action before the step.
type TurnBased struct {
	// ActionTimeout limits each try. The default is one minute.
	ActionTimeout time.Duration
	// Retries is how many more tries a participant gets after an invalid
	// action. The world does not move in between.
	Retries int
	Missing Missing
	// MaxSteps ends the attempt. The default is 1000.
	MaxSteps int
}

func (m TurnBased) String() string { return "turn-based" }

func (m TurnBased) validate() error {
	if m.ActionTimeout < 0 || m.Retries < 0 || m.MaxSteps < 0 {
		return errors.New("TurnBased: values must not be negative")
	}
	return nil
}

func (m TurnBased) withDefaults() TurnBased {
	if m.ActionTimeout == 0 {
		m.ActionTimeout = time.Minute
	}
	if m.MaxSteps == 0 {
		m.MaxSteps = 1000
	}
	if m.Missing == MissingDefault {
		m.Missing = Forfeit
	}
	return m
}

// Dynamic makes the world tick at a fixed rate whether or not anyone has
// acted. Each participant has at most one decision in flight. It decides on
// the newest observation, and its action applies at the first tick after it
// arrives.
type Dynamic struct {
	// TickRate is ticks per simulated second.
	TickRate int
	// Duration is the simulated time after which the attempt ends.
	Duration time.Duration
	// Clock defaults to WallClock{}.
	Clock Clock
	// DecideEvery asks a participant at most once every so many ticks. The
	// default is 1.
	DecideEvery int
	// ActionTimeout limits each decision in real time, whatever the clock.
	// The default is one minute.
	ActionTimeout time.Duration
	Missing       Missing
}

func (m Dynamic) String() string {
	return fmt.Sprintf("dynamic, %d ticks/s, %s", m.TickRate, m.withDefaults().Clock)
}

func (m Dynamic) validate() error {
	switch {
	case m.TickRate < 1 || m.TickRate > 1000:
		return errors.New("Dynamic.TickRate must be 1 to 1000 ticks per second")
	case m.Duration <= 0:
		return errors.New("Dynamic.Duration is required")
	case m.Missing == Forfeit:
		return errors.New("Dynamic.Missing must be NoOp or RepeatLast")
	case m.DecideEvery < 0 || m.ActionTimeout < 0:
		return errors.New("Dynamic: values must not be negative")
	}
	if s, ok := m.Clock.(Stepped); ok && s.Latency < 0 {
		return errors.New("Stepped.Latency must not be negative")
	}
	return nil
}

func (m Dynamic) withDefaults() Dynamic {
	if m.Clock == nil {
		m.Clock = WallClock{}
	}
	if m.DecideEvery == 0 {
		m.DecideEvery = 1
	}
	if m.ActionTimeout == 0 {
		m.ActionTimeout = time.Minute
	}
	if m.Missing == MissingDefault {
		m.Missing = NoOp
	}
	return m
}

func (m Dynamic) interval() time.Duration { return time.Second / time.Duration(m.TickRate) }

func (m Dynamic) ticks() int {
	return int((m.Duration + m.interval() - 1) / m.interval())
}

// Clock is the clock of a [Dynamic] simulation: [WallClock] or [Stepped].
type Clock interface {
	fmt.Stringer
	clock()
}

// WallClock ties simulated time to real time. A slow participant loses
// ticks, so it measures decision quality and speed together.
type WallClock struct{}

func (WallClock) clock()         {}
func (WallClock) String() string { return "wall clock" }

// Stepped moves simulated time only when the world ticks. The world pauses
// while a participant decides, so real speed does not matter and runs are
// deterministic.
type Stepped struct {
	// Latency is the reaction time charged to every decision. An action
	// takes effect this much simulated time late, rounded up to whole
	// ticks, on top of the tick it would normally apply at.
	Latency time.Duration
}

func (Stepped) clock() {}
func (s Stepped) String() string {
	if s.Latency > 0 {
		return fmt.Sprintf("stepped clock, %s latency", s.Latency)
	}
	return "stepped clock"
}
