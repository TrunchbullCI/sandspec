package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const gradeTimeout = 5 * time.Minute

// Record is what a grader sees. It includes hidden information, so it never
// goes to a participant.
type Record struct {
	Simulation string                 `json:"simulation"`
	Version    string                 `json:"version,omitempty"`
	Seed       uint64                 `json:"seed"`
	End        End                    `json:"end"`
	Forfeits   []string               `json:"forfeits,omitempty"`
	Steps      int                    `json:"steps"`
	Outcome    json.RawMessage        `json:"outcome,omitempty"`
	Players    map[string]PlayerStats `json:"players"`
	Events     []Event                `json:"events"`
}

// DecodeOutcome decodes the world's last Status.Outcome.
func (r Record) DecodeOutcome(v any) error {
	if len(r.Outcome) == 0 {
		return errors.New("the world reported no outcome")
	}
	return json.Unmarshal(r.Outcome, v)
}

// Grade is the grader's verdict.
type Grade struct {
	Pass    bool               `json:"pass"`
	Score   float64            `json:"score"`
	Players map[string]float64 `json:"players,omitempty"`
	Notes   string             `json:"notes,omitempty"`
}

// Grader grades a finished attempt: [GradeFunc] or [GradeProcess].
type Grader interface {
	grade(context.Context, Record, *launcher) (Grade, error)
}

// GradeFunc grades with Go code in the calling program.
type GradeFunc func(Record) (Grade, error)

func (f GradeFunc) grade(_ context.Context, r Record, _ *launcher) (Grade, error) { return f(r) }

type gradeProcess struct{ process Process }

// GradeProcess grades with a sandboxed process, started only after every other
// sandbox is gone. It reads one [Record] as JSON from standard input and
// writes one [Grade] as a line of JSON.
func GradeProcess(p Process) Grader { return gradeProcess{p} }

func (g gradeProcess) grade(ctx context.Context, r Record, l *launcher) (Grade, error) {
	ctx, cancel := context.WithTimeout(ctx, gradeTimeout)
	defer cancel()
	b, err := l.start(ctx, graderName, g.process)
	if err != nil {
		return Grade{}, err
	}
	if err := b.send(r); err != nil {
		return Grade{}, fmt.Errorf("grader: %w", err)
	}
	if err := b.proc.CloseInput(); err != nil {
		return Grade{}, fmt.Errorf("grader: %w", err)
	}
	line, err := b.line(ctx)
	if err != nil {
		return Grade{}, fmt.Errorf("grader did not answer: %w", err)
	}
	var grade Grade
	if err := json.Unmarshal(line, &grade); err != nil {
		return Grade{}, fmt.Errorf("grader sent an invalid grade: %w", err)
	}
	return grade, nil
}
