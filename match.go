package sim

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// match is one attempt in progress. Its world is only called from the
// goroutine that plays it.
type match[A, O any] struct {
	log    *Log
	schema *schema
	began  time.Time
	timed  bool // events carry real time

	world  World[A, O]
	seats  []*seat
	acting sync.WaitGroup

	status   Status
	steps    int
	end      End
	forfeits []string
	outcome  json.RawMessage
	overruns int
}

// seat is one participant during an attempt.
type seat struct {
	name     string
	player   Player
	turns    int
	rejected string // to tell the player on its next turn
	left     string
	last     json.RawMessage // last accepted action

	actions, rejections, missed, idle, delayTicks int
}

func (m *match[A, O]) add(e Event) {
	e.Step, e.at = m.steps, time.Now()
	if m.timed {
		e.WallMS = float64(time.Since(m.began).Microseconds()) / 1000
	}
	m.log.Events = append(m.log.Events, e)
}

func (m *match[A, O]) stats(mode Mode) map[string]PlayerStats {
	stats := map[string]PlayerStats{}
	for _, s := range m.seats {
		st := PlayerStats{
			Actions: s.actions, Rejected: s.rejections, Missed: s.missed,
			IdleTicks: s.idle, Left: s.left,
		}
		if d, ok := mode.(Dynamic); ok && s.actions > 0 {
			st.Delay = d.interval() * time.Duration(s.delayTicks) / time.Duration(s.actions)
		}
		if u, ok := s.player.(UsageReporter); ok {
			usage := u.Usage()
			st.Usage = &usage
		}
		stats[s.name] = st
	}
	return stats
}

func (m *match[A, O]) setStatus(s Status) (err error) {
	m.status = s
	m.outcome = nil
	if s.Outcome != nil {
		if m.outcome, err = canonical(s.Outcome); err != nil {
			return fmt.Errorf("world outcome: %w", err)
		}
	}
	return nil
}

func (m *match[A, O]) reset(s Setup) error {
	status, err := m.world.Reset(s)
	if err != nil {
		return fmt.Errorf("reset world: %w", err)
	}
	if err := m.setStatus(status); err != nil {
		return err
	}
	m.add(Event{Type: EventReset, Due: status.Due, Done: status.Done, Outcome: m.outcome})
	return nil
}

func (m *match[A, O]) observe(player string) (json.RawMessage, error) {
	o, err := m.world.Observe(player)
	if err != nil {
		return nil, fmt.Errorf("observe for %q: %w", player, err)
	}
	data, err := canonical(o)
	if err != nil {
		return nil, fmt.Errorf("observation for %q: %w", player, err)
	}
	return data, nil
}

// step moves the world with actions that have already passed Check.
func (m *match[A, O]) step(delta time.Duration, actions map[string]json.RawMessage) error {
	typed := map[string]A{}
	for p, data := range actions {
		var a A
		if err := json.Unmarshal(data, &a); err != nil {
			return fmt.Errorf("action of %q: %w", p, err)
		}
		typed[p] = a
	}
	status, err := m.world.Step(Step[A]{Number: m.steps + 1, Delta: delta, Actions: typed})
	if err != nil {
		return fmt.Errorf("step %d: %w", m.steps+1, err)
	}
	m.steps++
	if err := m.setStatus(status); err != nil {
		return err
	}
	m.add(Event{Type: EventStep, Actions: actions, Due: status.Due, Done: status.Done, Outcome: m.outcome})
	return nil
}

// check parses an answer and asks the world about it. A non-empty reason is a
// rejection.
func (m *match[A, O]) check(player string, answer json.RawMessage) (action json.RawMessage, reason string, err error) {
	var value any
	if err := json.Unmarshal(answer, &value); err != nil {
		return nil, "the action is not valid JSON", nil
	}
	if err := m.schema.resolved.Validate(value); err != nil {
		return nil, fmt.Sprintf("the action does not match its schema: %.400s", err), nil
	}
	var a A
	if err := json.Unmarshal(answer, &a); err != nil {
		return nil, fmt.Sprintf("the action does not match its type: %.400s", err), nil
	}
	if err := m.world.Check(player, a); err != nil {
		var broken brokenWorld
		if errors.As(err, &broken) {
			return nil, "", err
		}
		return nil, cmp.Or(err.Error(), "the action is not allowed"), nil
	}
	action, err = canonical(a)
	return action, "", err
}

// answer is what came back from one call to Player.Act.
type answer struct {
	action json.RawMessage
	err    error
}

// ask starts the seat's next decision.
func (m *match[A, O]) ask(ctx context.Context, s *seat, observation json.RawMessage, timeout time.Duration) <-chan answer {
	s.turns++
	turn := Turn{Number: s.turns, Observation: observation, Rejected: s.rejected}
	s.rejected = ""
	m.add(Event{Type: EventObserve, Player: s.name, Turn: s.turns, Observation: observation})
	result := make(chan answer, 1)
	m.acting.Go(func() {
		actCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		action, err := s.player.Act(actCtx, turn)
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		} else if errors.Is(err, context.DeadlineExceeded) {
			err = errMissed
		}
		result <- answer{action, err}
	})
	return result
}

var errMissed = errors.New("no action before the deadline")

// settle records an answer. It returns the accepted action, or nil when the
// player was rejected, missed or left. An error ends the attempt.
func (m *match[A, O]) settle(s *seat, a answer) (json.RawMessage, error) {
	var invalid *InvalidAction
	var left *PlayerLeft
	reason := ""
	var action json.RawMessage
	switch {
	case a.err == nil:
		var err error
		if action, reason, err = m.check(s.name, a.action); err != nil {
			return nil, err
		}
	case errors.Is(a.err, errMissed):
		s.missed++
		m.add(Event{Type: EventMiss, Player: s.name, Turn: s.turns})
		return nil, nil
	case errors.As(a.err, &invalid):
		reason = invalid.Reason
	case errors.As(a.err, &left):
		s.left = left.Reason
		m.add(Event{Type: EventLeave, Player: s.name, Turn: s.turns, Reason: left.Reason})
		return nil, nil
	default:
		return nil, fmt.Errorf("participant %q: %w", s.name, a.err)
	}
	if reason != "" {
		s.rejected = reason
		s.rejections++
		m.add(Event{Type: EventReject, Player: s.name, Turn: s.turns, Reason: reason, Action: loggable(a.action)})
		return nil, nil
	}
	s.actions++
	s.last = action
	m.add(Event{Type: EventAction, Player: s.name, Turn: s.turns, Action: action})
	return action, nil
}

// loggable keeps a rejected answer in the log if it is reasonable JSON.
func loggable(answer json.RawMessage) json.RawMessage {
	if len(answer) > 4096 || !json.Valid(answer) {
		return nil
	}
	data, err := canonical(answer)
	if err != nil {
		return nil
	}
	return data
}

// fill returns the action to use for a seat without a new one, if any.
func (m *match[A, O]) fill(s *seat, policy Missing) (json.RawMessage, error) {
	if policy != RepeatLast || s.last == nil {
		return nil, nil
	}
	action, reason, err := m.check(s.name, s.last)
	if err != nil || reason != "" {
		return nil, err
	}
	return action, nil
}

func (m *match[A, O]) playTurns(ctx context.Context, mode TurnBased) error {
	for !m.status.Done {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.steps >= mode.MaxSteps {
			m.end = EndLimit
			return nil
		}
		due, err := m.due()
		if err != nil {
			return err
		}
		actions, err := m.decide(ctx, mode, due)
		if err != nil {
			return err
		}
		for _, s := range due {
			if actions[s.name] != nil {
				continue
			}
			if mode.Missing == Forfeit {
				m.forfeits = append(m.forfeits, s.name)
				continue
			}
			action, err := m.fill(s, mode.Missing)
			if err != nil {
				return err
			}
			if action != nil {
				actions[s.name] = action
			}
		}
		if len(m.forfeits) > 0 {
			m.end = EndForfeit
			return nil
		}
		if err := m.step(0, actions); err != nil {
			return err
		}
	}
	m.end = EndDone
	return nil
}

func (m *match[A, O]) due() ([]*seat, error) {
	var due []*seat
	for _, s := range m.seats {
		if slices.Contains(m.status.Due, s.name) {
			due = append(due, s)
		}
	}
	if len(due) == 0 || len(due) != len(m.status.Due) {
		return nil, fmt.Errorf("after step %d the world is not done and Due is [%s]; it must name one or more participants, each once",
			m.steps, strings.Join(m.status.Due, " "))
	}
	return due, nil
}

// decide asks every due seat at once, and asks again after a rejection until
// the retries run out. The world does not move.
func (m *match[A, O]) decide(ctx context.Context, mode TurnBased, due []*seat) (map[string]json.RawMessage, error) {
	actions := map[string]json.RawMessage{}
	for try := 0; try <= mode.Retries && len(due) > 0; try++ {
		var asked []*seat
		var answers []<-chan answer
		for _, s := range due {
			if s.left != "" {
				continue
			}
			o, err := m.observe(s.name)
			if err != nil {
				return nil, err
			}
			asked = append(asked, s)
			answers = append(answers, m.ask(ctx, s, o, mode.ActionTimeout))
		}
		due = nil
		for i, s := range asked {
			action, err := m.settle(s, <-answers[i])
			if err != nil {
				return nil, err
			}
			if action != nil {
				actions[s.name] = action
			} else if s.rejected != "" {
				due = append(due, s)
			}
		}
	}
	return actions, nil
}

// decision is an answer on its way in a dynamic simulation.
type decision struct {
	answers <-chan answer
	answer  answer
	askedAt int // steps taken when the player was asked
	ready   int // stepped clock: the tick that applies it
}

func (m *match[A, O]) playDynamic(ctx context.Context, mode Dynamic) error {
	stepped, isStepped := mode.Clock.(Stepped)
	m.timed = !isStepped
	interval := mode.interval()
	latency := int((stepped.Latency + interval - 1) / interval)
	inFlight := make([]*decision, len(m.seats))
	nextAsk := make([]int, len(m.seats))
	start := time.Now()

	for tick := 1; !m.status.Done; tick++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if tick > mode.ticks() {
			m.end = EndLimit
			return nil
		}
		var asked []*decision
		for i, s := range m.seats {
			if s.left != "" || inFlight[i] != nil || m.steps < nextAsk[i] {
				continue
			}
			o, err := m.observe(s.name)
			if err != nil {
				return err
			}
			inFlight[i] = &decision{
				answers: m.ask(ctx, s, o, mode.ActionTimeout),
				askedAt: m.steps, ready: tick + latency,
			}
			nextAsk[i] = m.steps + mode.DecideEvery
			asked = append(asked, inFlight[i])
		}
		if isStepped {
			for _, d := range asked {
				d.answer = <-d.answers
			}
		} else if err := m.waitUntil(ctx, start.Add(time.Duration(tick)*interval), interval); err != nil {
			return err
		}

		actions := map[string]json.RawMessage{}
		for i, s := range m.seats {
			d := inFlight[i]
			if d != nil && isStepped && d.ready > tick {
				d = nil
			} else if d != nil && !isStepped {
				select {
				case d.answer = <-d.answers:
				default:
					d = nil
				}
			}
			var action json.RawMessage
			var err error
			if d != nil {
				inFlight[i] = nil
				if action, err = m.settle(s, d.answer); err != nil {
					return err
				}
			}
			if action != nil {
				s.delayTicks += tick - d.askedAt
			} else {
				s.idle++
				if action, err = m.fill(s, mode.Missing); err != nil {
					return err
				}
			}
			if action != nil {
				actions[s.name] = action
			}
		}
		if err := m.step(interval, actions); err != nil {
			return err
		}
	}
	m.end = EndDone
	return nil
}

func (m *match[A, O]) waitUntil(ctx context.Context, t time.Time, interval time.Duration) error {
	wait := time.Until(t)
	if wait < -interval {
		m.overruns++
	}
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
