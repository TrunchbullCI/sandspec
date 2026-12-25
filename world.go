package sim

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"
)

// World is the environment. The engine calls it from one goroutine at a time.
type World[A, O any] interface {
	// Reset returns the world to its start for a seed. It must not keep
	// anything from an earlier attempt.
	Reset(Setup) (Status, error)
	// Observe returns what a player may see now.
	Observe(player string) (O, error)
	// Check returns an error if the player may not take the action now. The
	// player is shown the error text. Check must not change the world.
	Check(player string, action A) error
	// Step moves the world.
	Step(Step[A]) (Status, error)
}

// Setup starts an attempt.
type Setup struct {
	Seed    uint64
	Players []string
}

// Rand returns a new random source for the attempt's seed.
func (s Setup) Rand() *rand.Rand { return rand.New(rand.NewPCG(s.Seed, 0x5eed)) }

// Step is one move of the world.
type Step[A any] struct {
	// Number counts from 1.
	Number int
	// Delta is the simulated time this step covers, zero when turn-based.
	Delta time.Duration
	// Actions holds the checked action of each player that has one.
	Actions map[string]A
}

// Status is what the world tells the engine after a reset or a step.
type Status struct {
	// Due names the players who act next. Dynamic simulations ignore it.
	Due []string
	// Done ends the attempt.
	Done bool
	// Outcome is recorded for the grader. Participants never receive it.
	Outcome any
}

// WorldSource provides a world for each attempt: [InProcess] or [InSandbox].
type WorldSource[A, O any] interface {
	open(context.Context, *launcher) (World[A, O], error)
}

type inProcess[A, O any] func() World[A, O]

// InProcess runs the world as Go code in the calling program. Its state is out
// of reach of every sandbox.
func InProcess[A, O any](newWorld func() World[A, O]) WorldSource[A, O] {
	return inProcess[A, O](newWorld)
}

func (f inProcess[A, O]) open(context.Context, *launcher) (World[A, O], error) { return f(), nil }

type inSandbox[A, O any] struct{ process Process }

// InSandbox runs the world as a sandboxed process that speaks the protocol of
// [ServeWorld].
func InSandbox[A, O any](p Process) WorldSource[A, O] { return inSandbox[A, O]{p} }

func (s inSandbox[A, O]) open(ctx context.Context, l *launcher) (World[A, O], error) {
	b, err := l.start(ctx, worldName, s.process)
	if err != nil {
		return nil, err
	}
	return &remoteWorld[A, O]{ctx: ctx, box: b}, nil
}

const worldTimeout = 30 * time.Second

type worldRequest struct {
	Op      string                     `json:"op"`
	Seed    uint64                     `json:"seed,omitempty"`
	Players []string                   `json:"players,omitempty"`
	Player  string                     `json:"player,omitempty"`
	Action  json.RawMessage            `json:"action,omitempty"`
	Number  int                        `json:"number,omitempty"`
	DeltaMS float64                    `json:"delta_ms,omitempty"`
	Actions map[string]json.RawMessage `json:"actions,omitempty"`
}

type worldReply struct {
	Error       string          `json:"error,omitempty"`
	Rejected    string          `json:"rejected,omitempty"`
	Observation json.RawMessage `json:"observation,omitempty"`
	Due         []string        `json:"due,omitempty"`
	Done        bool            `json:"done,omitempty"`
	Outcome     json.RawMessage `json:"outcome,omitempty"`
}

type remoteWorld[A, O any] struct {
	ctx context.Context
	box *box
}

func (w *remoteWorld[A, O]) call(req worldRequest) (worldReply, error) {
	ctx, cancel := context.WithTimeout(w.ctx, worldTimeout)
	defer cancel()
	var reply worldReply
	if err := w.box.send(req); err != nil {
		return reply, fmt.Errorf("world: %w", err)
	}
	line, err := w.box.line(ctx)
	if err != nil {
		return reply, fmt.Errorf("world did not answer %q: %w", req.Op, err)
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return reply, fmt.Errorf("world sent an invalid reply to %q: %w", req.Op, err)
	}
	if reply.Error != "" {
		return reply, fmt.Errorf("world: %s", reply.Error)
	}
	return reply, nil
}

func (r worldReply) status() Status {
	s := Status{Due: r.Due, Done: r.Done}
	if len(r.Outcome) > 0 {
		s.Outcome = r.Outcome
	}
	return s
}

func (w *remoteWorld[A, O]) Reset(s Setup) (Status, error) {
	r, err := w.call(worldRequest{Op: "reset", Seed: s.Seed, Players: s.Players})
	return r.status(), err
}

func (w *remoteWorld[A, O]) Observe(player string) (O, error) {
	var o O
	r, err := w.call(worldRequest{Op: "observe", Player: player})
	if err != nil {
		return o, err
	}
	if err := json.Unmarshal(r.Observation, &o); err != nil {
		return o, fmt.Errorf("world sent an invalid observation: %w", err)
	}
	return o, nil
}

// brokenWorld marks an error from Check that is the world's fault, not the
// player's.
type brokenWorld struct{ error }

func (w *remoteWorld[A, O]) Check(player string, action A) error {
	data, err := json.Marshal(action)
	if err != nil {
		return brokenWorld{err}
	}
	r, err := w.call(worldRequest{Op: "check", Player: player, Action: data})
	if err != nil {
		return brokenWorld{err}
	}
	if r.Rejected != "" {
		return errors.New(r.Rejected)
	}
	return nil
}

func (w *remoteWorld[A, O]) Step(s Step[A]) (Status, error) {
	actions := map[string]json.RawMessage{}
	for p, a := range s.Actions {
		data, err := json.Marshal(a)
		if err != nil {
			return Status{}, err
		}
		actions[p] = data
	}
	r, err := w.call(worldRequest{
		Op: "step", Number: s.Number, Actions: actions,
		DeltaMS: float64(s.Delta) / float64(time.Millisecond),
	})
	return r.status(), err
}

// ServeWorld runs a world over JSON lines until r ends. Use it in the main
// function of a Go program that runs as an [InSandbox] world. Programs in
// other languages can speak the same protocol; README.md describes it.
func ServeWorld[A, O any](w World[A, O], r io.Reader, out io.Writer) error {
	in := bufio.NewScanner(r)
	in.Buffer(nil, maxLine)
	enc := json.NewEncoder(out)
	for in.Scan() {
		var req worldRequest
		if err := json.Unmarshal(in.Bytes(), &req); err != nil {
			return err
		}
		reply, err := serveWorldCall(w, req)
		if err != nil {
			reply = worldReply{Error: err.Error()}
		}
		if err := enc.Encode(reply); err != nil {
			return err
		}
	}
	return in.Err()
}

func serveWorldCall[A, O any](w World[A, O], req worldRequest) (worldReply, error) {
	status := func(s Status, err error) (worldReply, error) {
		if err != nil {
			return worldReply{}, err
		}
		r := worldReply{Due: s.Due, Done: s.Done}
		if s.Outcome != nil {
			r.Outcome, err = json.Marshal(s.Outcome)
		}
		return r, err
	}
	switch req.Op {
	case "reset":
		return status(w.Reset(Setup{Seed: req.Seed, Players: req.Players}))
	case "observe":
		o, err := w.Observe(req.Player)
		if err != nil {
			return worldReply{}, err
		}
		data, err := json.Marshal(o)
		return worldReply{Observation: data}, err
	case "check":
		var a A
		if err := json.Unmarshal(req.Action, &a); err != nil {
			return worldReply{}, err
		}
		if err := w.Check(req.Player, a); err != nil {
			return worldReply{Rejected: err.Error()}, nil
		}
		return worldReply{}, nil
	case "step":
		actions := map[string]A{}
		for p, data := range req.Actions {
			var a A
			if err := json.Unmarshal(data, &a); err != nil {
				return worldReply{}, err
			}
			actions[p] = a
		}
		return status(w.Step(Step[A]{
			Number: req.Number, Actions: actions,
			Delta: time.Duration(req.DeltaMS * float64(time.Millisecond)),
		}))
	}
	return worldReply{}, fmt.Errorf("unknown op %q", req.Op)
}
