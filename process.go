package sim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TrunchbullCI/sandspec/backend"
)

// maxLine is the longest line accepted from a process.
const maxLine = 1 << 20

const stopTimeout = 20 * time.Second

// launcher starts the sandboxes of one attempt.
type launcher struct {
	session  backend.Session
	defaults boxDefaults

	mu    sync.Mutex
	boxes []*box
}

func (l *launcher) start(ctx context.Context, name string, p Process) (*box, error) {
	spec, err := p.spec(name, l.defaults)
	if err != nil {
		return nil, err
	}
	proc, err := l.session.Start(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("start %q: %w", name, err)
	}
	b := &box{name: name, proc: proc, lines: make(chan []byte)}
	l.mu.Lock()
	l.boxes = append(l.boxes, b)
	l.mu.Unlock()
	if missing := backend.Missing(proc.Enforced()); len(missing) > 0 {
		return nil, fmt.Errorf("start %q: %w", name, &backend.UnavailableError{
			Protection: strings.Join(missing, ", "),
			Reason:     "the sandbox backend did not confirm it",
		})
	}
	go b.read()
	return b, nil
}

// stop ends every sandbox started so far and returns their reports.
func (l *launcher) stop() (map[string]ProcessReport, error) {
	l.mu.Lock()
	boxes := slices.Clone(l.boxes)
	l.mu.Unlock()
	reports := map[string]ProcessReport{}
	var errs []error
	for _, b := range boxes {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		err := b.stop(ctx)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("stop %q: %w", b.name, err))
			continue
		}
		reports[b.name] = ProcessReport{
			Image: b.proc.Image(), Enforced: b.proc.Enforced(),
			Exit: b.ended, Stderr: b.proc.Diagnostics(),
		}
	}
	return reports, errors.Join(errs...)
}

// box is a running sandbox that speaks JSON lines.
type box struct {
	name  string
	proc  backend.Process
	lines chan []byte

	tooLong atomic.Bool

	stopOnce sync.Once
	stopErr  error
	ended    string
}

func (b *box) read() {
	defer close(b.lines)
	s := bufio.NewScanner(b.proc.Output())
	s.Buffer(nil, maxLine)
	for s.Scan() {
		line := bytes.TrimSpace(s.Bytes())
		if len(line) > 0 {
			b.lines <- bytes.Clone(line)
		}
	}
	b.tooLong.Store(errors.Is(s.Err(), bufio.ErrTooLong))
}

func (b *box) stop(ctx context.Context) error {
	b.stopOnce.Do(func() {
		select {
		case <-b.proc.Done():
			b.ended = b.proc.Exit().String()
		default:
			b.ended = "stopped at the end of the attempt"
		}
		b.stopErr = b.proc.Stop(ctx)
		go func() {
			for range b.lines {
			}
		}()
	})
	return b.stopErr
}

func (b *box) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := b.proc.Write(append(data, '\n')); err != nil {
		return b.left(err)
	}
	return nil
}

// left explains why the process can no longer take part.
func (b *box) left(fallback error) error {
	select {
	case <-b.proc.Done():
		if exit := b.proc.Exit(); exit.Lost {
			return errors.New(exit.String())
		}
		reason := b.proc.Exit().String()
		if text := lastLine(b.proc.Diagnostics()); text != "" {
			reason += ": " + text
		}
		return &PlayerLeft{Reason: reason}
	case <-time.After(time.Second):
	}
	if b.tooLong.Load() {
		return &PlayerLeft{Reason: "wrote a line over 1 MiB"}
	}
	if fallback != nil {
		return &PlayerLeft{Reason: fallback.Error()}
	}
	return &PlayerLeft{Reason: "closed its output"}
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndexByte(s, '\n')+1:])
}

func (b *box) line(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case line, ok := <-b.lines:
		if !ok {
			return nil, b.left(nil)
		}
		return line, nil
	}
}

type playerStart struct {
	Type         string          `json:"type"`
	Player       string          `json:"player"`
	Players      []string        `json:"players"`
	Instructions string          `json:"instructions,omitempty"`
	ActionSchema json.RawMessage `json:"action_schema"`
}

type playerTurn struct {
	Type        string          `json:"type"`
	Turn        int             `json:"turn"`
	Rejected    string          `json:"rejected,omitempty"`
	Observation json.RawMessage `json:"observation"`
}

type playerAnswer struct {
	Turn   int             `json:"turn"`
	Action json.RawMessage `json:"action"`
}

// Join starts the process in its own sandbox.
func (p Process) Join(ctx context.Context, seat Seat) (Player, error) {
	if seat.launcher == nil {
		return nil, errors.New("a Process agent can only join through Simulation.Run")
	}
	b, err := seat.launcher.start(ctx, seat.Player, p)
	if err != nil {
		return nil, err
	}
	// A process that already exited is reported on its first turn.
	_ = b.send(playerStart{
		Type: "start", Player: seat.Player, Players: seat.Players,
		Instructions: seat.Instructions, ActionSchema: seat.ActionSchema,
	})
	return processPlayer{b}, nil
}

type processPlayer struct{ box *box }

func (p processPlayer) Act(ctx context.Context, t Turn) (json.RawMessage, error) {
	err := p.box.send(playerTurn{
		Type: "observe", Turn: t.Number, Rejected: t.Rejected, Observation: t.Observation,
	})
	if err != nil {
		return nil, err
	}
	for {
		line, err := p.box.line(ctx)
		if err != nil {
			return nil, err
		}
		var a playerAnswer
		if json.Unmarshal(line, &a) != nil || a.Turn > t.Number || len(a.Action) == 0 {
			return nil, &InvalidAction{fmt.Sprintf(
				`answer with one JSON object per line: {"turn":%d,"action":...}`, t.Number)}
		}
		if a.Turn == t.Number {
			return a.Action, nil
		}
	}
}

func (p processPlayer) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	return p.box.stop(ctx)
}
