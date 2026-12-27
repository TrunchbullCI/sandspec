package sim

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

const logFormat = 1

// Log records one attempt. It contains every player's observations and the
// seed, so treat it as private.
type Log struct {
	Format     int      `json:"format"`
	Simulation string   `json:"simulation"`
	Version    string   `json:"version,omitempty"`
	Mode       string   `json:"mode"`
	Seed       uint64   `json:"seed"`
	Players    []string `json:"players"`
	Events     []Event  `json:"-"`
}

// EventType names a kind of [Event].
type EventType string

const (
	EventReset   EventType = "reset"
	EventObserve EventType = "observe"
	EventAction  EventType = "action" // an action the world accepted
	EventReject  EventType = "reject"
	EventMiss    EventType = "miss" // a decision that timed out
	EventLeave   EventType = "leave"
	EventStep    EventType = "step"
	EventEnd     EventType = "end"
	EventGrade   EventType = "grade"
)

// Event is one line of a [Log]. Step is the number of steps the world had
// taken, so an observation of the starting world has step 0.
type Event struct {
	Type        EventType                  `json:"type"`
	Step        int                        `json:"step"`
	Player      string                     `json:"player,omitempty"`
	Turn        int                        `json:"turn,omitempty"`
	Observation json.RawMessage            `json:"observation,omitempty"`
	Action      json.RawMessage            `json:"action,omitempty"`
	Actions     map[string]json.RawMessage `json:"actions,omitempty"`
	Reason      string                     `json:"reason,omitempty"`
	Forfeits    []string                   `json:"forfeits,omitempty"`
	Due         []string                   `json:"due,omitempty"`
	Done        bool                       `json:"done,omitempty"`
	Outcome     json.RawMessage            `json:"outcome,omitempty"`
	Grade       *Grade                     `json:"grade,omitempty"`
	// WallMS is real time since the attempt began. Only wall-clock
	// simulations record it, so other logs are identical between runs.
	WallMS float64 `json:"wall_ms,omitempty"`

	at time.Time // of every event, for the results of a scenario
}

// WriteTo writes the log as JSON lines: a header, then one line per event.
func (l *Log) WriteTo(w io.Writer) (int64, error) {
	c := &countWriter{w: w}
	enc := json.NewEncoder(c)
	if err := enc.Encode(l); err != nil {
		return c.n, err
	}
	for _, e := range l.Events {
		if err := enc.Encode(e); err != nil {
			return c.n, err
		}
	}
	return c.n, nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// ReadLog reads a log written by [Log.WriteTo].
func ReadLog(r io.Reader) (*Log, error) {
	dec := json.NewDecoder(bufio.NewReader(r))
	var l Log
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("read log header: %w", err)
	}
	if l.Format != logFormat {
		return nil, fmt.Errorf("log format %d is not supported, want %d", l.Format, logFormat)
	}
	for {
		var e Event
		if err := dec.Decode(&e); err == io.EOF {
			return &l, nil
		} else if err != nil {
			return nil, fmt.Errorf("read log event %d: %w", len(l.Events)+1, err)
		}
		l.Events = append(l.Events, e)
	}
}

// canonical encodes v the way a log line would hold it, so values can be
// compared byte by byte.
func canonical(v any) (json.RawMessage, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(json.RawMessage(data))
}
