package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Replay plays a log against a fresh world and grades it again. It calls no
// participant. It fails if the world does not reproduce every observation,
// every accepted or refused action, and the outcome.
//
// The returned attempt has the new grade, so Replay also re-grades old runs
// after a grader changes.
func (s Simulation[A, O]) Replay(ctx context.Context, log *Log, o Options) (*Attempt, error) {
	if log.Simulation != s.Name || log.Version != s.Version {
		return nil, fmt.Errorf("the log is from %s %q, not %s %q", log.Simulation, log.Version, s.Name, s.Version)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	schema, err := actionSchema[A]()
	if err != nil {
		return nil, err
	}
	session := newLazySession(o.Backend)
	defer session.Close()
	defaults := s.boxDefaults()
	l := &launcher{session: session, defaults: defaults}
	defer l.stop()

	began := time.Now()
	m := &match[A, O]{log: &Log{}, schema: schema, began: began}
	if m.world, err = s.World.open(ctx, l); err != nil {
		return nil, err
	}
	a := &Attempt{Number: 1, Seed: log.Seed, Log: log, Processes: map[string]ProcessReport{}}
	seats := map[string]*seat{}
	for _, p := range log.Players {
		seats[p] = &seat{name: p}
		m.seats = append(m.seats, seats[p])
	}
	for i, e := range log.Events {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := m.replay(e, log, seats, a); err != nil {
			return nil, fmt.Errorf("replay event %d (%s, step %d): %w", i+1, e.Type, e.Step, err)
		}
	}
	if a.End == "" {
		return nil, errors.New("the log has no end; the attempt broke before it finished")
	}
	a.Steps, a.Outcome, a.Players = m.steps, m.outcome, m.stats(TurnBased{})
	reports, err := l.stop()
	if err != nil {
		return nil, err
	}
	a.Processes = reports
	if s.Grader != nil {
		gl := &launcher{session: session, defaults: defaults}
		grade, err := s.Grader.grade(ctx, a.record(s.Name, s.Version), gl)
		reports, stopErr := gl.stop()
		if err := errors.Join(err, stopErr); err != nil {
			return nil, err
		}
		if r, ok := reports[graderName]; ok {
			a.Processes[graderName] = r
		}
		a.Grade = &grade
	}
	a.Duration = time.Since(began)
	return a, nil
}

func same(what string, got, want json.RawMessage) error {
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%s differs: the world gave %.200s, the log has %.200s", what, got, want)
	}
	return nil
}

func (m *match[A, O]) sameStatus(e Event) error {
	if !slices.Equal(m.status.Due, e.Due) || m.status.Done != e.Done {
		return fmt.Errorf("status differs: due %v done %t, the log has due %v done %t",
			m.status.Due, m.status.Done, e.Due, e.Done)
	}
	return same("outcome", m.outcome, e.Outcome)
}

func (m *match[A, O]) replay(e Event, log *Log, seats map[string]*seat, a *Attempt) error {
	s := seats[e.Player]
	if s == nil && e.Player != "" {
		return fmt.Errorf("unknown player %q", e.Player)
	}
	switch e.Type {
	case EventReset:
		if err := m.reset(Setup{Seed: log.Seed, Players: log.Players}); err != nil {
			return err
		}
		return m.sameStatus(e)
	case EventObserve:
		o, err := m.observe(e.Player)
		if err != nil {
			return err
		}
		return same("observation", o, e.Observation)
	case EventAction:
		action, reason, err := m.check(e.Player, e.Action)
		if err != nil {
			return err
		}
		if reason != "" {
			return fmt.Errorf("the world now refuses the action: %s", reason)
		}
		s.actions++
		return same("action", action, e.Action)
	case EventReject:
		s.rejections++
		if e.Action == nil {
			return nil
		}
		_, reason, err := m.check(e.Player, e.Action)
		if err == nil && reason == "" {
			err = errors.New("the world now accepts an action it refused")
		}
		return err
	case EventMiss:
		s.missed++
	case EventLeave:
		s.left = e.Reason
	case EventStep:
		if err := m.step(0, e.Actions); err != nil {
			return err
		}
		return m.sameStatus(e)
	case EventEnd:
		a.End, a.Forfeits = End(e.Reason), e.Forfeits
		return same("outcome", m.outcome, e.Outcome)
	}
	return nil
}
