package sim

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/redact"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// scene is what the results say about an attempt of a [Scenario], besides
// what is in the [Attempt].
type scene struct {
	asked        time.Time // when its machine was asked for
	began, ended time.Time // of play
	stage        string    // where it was when it broke
	base, arch   string
	moments      []moment
	// These logs were read, and these were full.
	transcript, connections       bool
	transcriptCut, connectionsCut bool
	removed                       int // secrets
}

// moment is a line of events.jsonl.
type moment struct {
	at           time.Time
	kind         string
	name, detail string
	ok           bool
	turn         int
	asked        time.Time
	result       string
	grade        *Grade
}

func (s *scene) add(m moment) {
	m.at = time.Now()
	s.moments = append(s.moments, m)
}

// complete reads what the machine has recorded, before it is gone.
func (s *scene) complete(ctx context.Context, l *sandbox.Live, a *Attempt) *scene {
	stopped := ctx.Err() != nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	s.base, s.arch = l.Report().Base, l.Report().Arch
	var err error
	a.Connections, err = l.Connections(ctx)
	s.connections = err == nil
	err = l.Transcript(ctx, false, func(e sandbox.RunEvent) { a.Transcript = append(a.Transcript, e) })
	s.transcript = err == nil
	s.transcriptCut, s.connectionsCut, _ = l.Truncated(ctx)

	if !s.began.IsZero() {
		s.moments = append(s.moments, moment{at: s.began, kind: "start"})
	}
	s.follow(a.Log.Events)
	if a.Err != nil {
		if stopped {
			s.stage = "stopped"
		}
		now := time.Now()
		if s.ended.IsZero() {
			s.ended = now
		}
		s.moments = append(s.moments, moment{at: now, kind: "error", name: s.stage, detail: a.Err.Error()})
	}
	slices.SortStableFunc(s.moments, func(a, b moment) int { return a.at.Compare(b.at) })
	return s
}

// follow adds what the engine wrote down.
func (s *scene) follow(events []Event) {
	asked := map[string]time.Time{}
	finished := map[string]bool{} // said so with its last answer
	results := map[EventType]string{EventAction: "acted", EventReject: "rejected", EventMiss: "missed", EventLeave: "left"}
	for _, e := range events {
		switch e.Type {
		case EventObserve:
			asked[e.Player] = e.at
		case EventAction, EventReject, EventMiss, EventLeave:
			var c Command
			if e.Type == EventAction && json.Unmarshal(e.Action, &c) == nil && c.Run == "" {
				// It only looked, or says again that it is done: a Dynamic
				// scenario goes on, and keeps asking.
				if !c.Done || finished[e.Player] {
					continue
				}
			}
			finished[e.Player] = c.Done
			s.moments = append(s.moments, moment{at: e.at, kind: "turn", name: e.Player, turn: e.Turn, asked: asked[e.Player], result: results[e.Type], detail: e.Reason})
		case EventEnd:
			s.ended = e.at
			s.moments = append(s.moments, moment{at: e.at, kind: "end", detail: e.Reason})
		case EventGrade:
			s.moments = append(s.moments, moment{at: e.at, kind: "grade", grade: e.Grade})
		}
	}
}

// cleanError hides a secret in the text of an error.
type cleanError struct {
	error
	text string
}

func (e cleanError) Error() string { return e.text }
func (e cleanError) Unwrap() error { return e.error }

// clean removes secrets from everything in the attempt.
func (a *Attempt) clean(r *redact.Remover) {
	text := func(parts ...*string) {
		for _, s := range parts {
			*s = r.Text(*s)
		}
	}
	raw := func(m *json.RawMessage) { *m = r.Bytes(*m) }

	type stream struct {
		run int
		err bool
	}
	pieces := map[stream][]*string{}
	for i := range a.Transcript {
		e := &a.Transcript[i]
		e.Start = slices.Clone(e.Start)
		for j := range e.Start {
			text(&e.Start[j])
		}
		if e.Exit != nil {
			text(&e.Exit.Reason)
		}
		pieces[stream{e.Run, false}] = append(pieces[stream{e.Run, false}], &e.Out)
		pieces[stream{e.Run, true}] = append(pieces[stream{e.Run, true}], &e.Err)
	}
	for _, p := range pieces {
		r.Pieces(p)
	}
	for i := range a.Connections {
		c := &a.Connections[i].Connection
		text(&c.Address, &c.Name, &c.Reason, &c.Rule, &c.Method)
	}
	a.Harnesses = maps.Clone(a.Harnesses)
	for name, h := range a.Harnesses {
		text(&h.Text, &h.Error, &h.Exit.Reason)
		h.Output, h.Stderr = r.Bytes(h.Output), r.Bytes(h.Stderr)
		a.Harnesses[name] = h
	}
	for name, p := range a.Players {
		text(&p.Left)
		a.Players[name] = p
	}
	if a.Grade != nil {
		text(&a.Grade.Notes)
	}
	raw(&a.Outcome)
	if a.Log != nil {
		for i := range a.Log.Events {
			e := &a.Log.Events[i]
			text(&e.Reason)
			raw(&e.Observation)
			raw(&e.Action)
			raw(&e.Outcome)
			e.Actions = maps.Clone(e.Actions)
			for p, action := range e.Actions {
				e.Actions[p] = r.Bytes(action)
			}
			if e.Grade != nil {
				text(&e.Grade.Notes)
			}
		}
	}
	if a.Err != nil {
		if s := r.Text(a.Err.Error()); s != a.Err.Error() {
			a.Err = cleanError{a.Err, s}
		}
	}
	if a.Recording != nil {
		text(&a.Recording.Error)
		for i := range a.Recording.Pictures {
			text(&a.Recording.Pictures[i].Detail)
		}
	}
	if a.scene != nil {
		for i := range a.scene.moments {
			text(&a.scene.moments[i].name, &a.scene.moments[i].detail)
		}
		a.scene.removed = r.Count
	}
}
