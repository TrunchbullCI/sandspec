package sim

import (
	"context"
	"encoding/json"
	"fmt"
)

// Agent fills a participant's seat: [Script], [Process], [Model], or your own
// implementation.
type Agent interface {
	// Join is called once per attempt and must return a player with no
	// memory of earlier attempts.
	Join(ctx context.Context, seat Seat) (Player, error)
}

// Seat is what an agent learns when it joins.
type Seat struct {
	Player       string
	Players      []string
	Instructions string
	// ActionSchema is the JSON Schema of an action.
	ActionSchema json.RawMessage

	launcher *launcher
}

// Player decides for one participant during one attempt.
type Player interface {
	// Act returns the player's action as JSON. When ctx ends first, the
	// decision counts as missed. An [InvalidAction] error counts as an
	// invalid action, and a [PlayerLeft] error means the player is out.
	// Any other error ends the attempt without a grade, because it is not
	// the player's doing.
	Act(ctx context.Context, turn Turn) (json.RawMessage, error)
	Close() error
}

// Turn asks a player for one decision.
type Turn struct {
	// Number counts this player's turns from 1, retries included.
	Number      int
	Observation json.RawMessage
	// Rejected says why the player's previous action was refused.
	Rejected string
}

// InvalidAction reports an answer that is not a usable action.
type InvalidAction struct{ Reason string }

func (e *InvalidAction) Error() string { return e.Reason }

// PlayerLeft reports a player that can no longer act, such as a process that
// exited.
type PlayerLeft struct{ Reason string }

func (e *PlayerLeft) Error() string { return "player left: " + e.Reason }

// Usage counts model tokens.
type Usage struct {
	Requests     int `json:"requests"`
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// UsageReporter is implemented by players that use a paid model.
type UsageReporter interface{ Usage() Usage }

// Script is an agent written in Go. newPlayer runs once per attempt, so state
// it creates does not leak into the next one. Scripts run in the calling
// program and are trusted.
func Script[A, O any](newPlayer func() func(O) (A, error)) Agent {
	return script[A, O](newPlayer)
}

type script[A, O any] func() func(O) (A, error)

func (s script[A, O]) Join(context.Context, Seat) (Player, error) {
	return scriptPlayer[A, O](s()), nil
}

type scriptPlayer[A, O any] func(O) (A, error)

func (p scriptPlayer[A, O]) Act(_ context.Context, t Turn) (json.RawMessage, error) {
	var o O
	if err := json.Unmarshal(t.Observation, &o); err != nil {
		return nil, fmt.Errorf("script cannot read the observation: %w", err)
	}
	a, err := p(o)
	if err != nil {
		return nil, err
	}
	return json.Marshal(a)
}

func (p scriptPlayer[A, O]) Close() error { return nil }
