// Package wire is the protocol between the library and the simbox helper: one
// JSON object per line in each direction.
package wire

import "encoding/json"

// Version changes whenever the two sides would misunderstand each other.
const Version = 1

// Operations the library sends.
const (
	Start      = "start"
	Input      = "input"
	CloseInput = "close_input"
	Stop       = "stop"
)

// Events the helper sends.
const (
	Hello   = "hello"
	Started = "started"
	Failed  = "failed"
	Output  = "output"
	Errors  = "errors"
	Exited  = "exited"
	Stopped = "stopped"
)

// Request is sent to the helper. ID names a process for its whole life.
type Request struct {
	ID   int             `json:"id"`
	Op   string          `json:"op"`
	Spec json.RawMessage `json:"spec,omitempty"`
	Data []byte          `json:"data,omitempty"`
}

// Event is sent by the helper.
type Event struct {
	ID      int    `json:"id,omitempty"`
	Type    string `json:"type"`
	Version int    `json:"version,omitempty"`
	Data    []byte `json:"data,omitempty"`
	// Error explains Failed, and Stopped when something was left behind.
	Error string `json:"error,omitempty"`
	// Protection is set on Failed when a protection is unavailable.
	Protection string          `json:"protection,omitempty"`
	Enforced   json.RawMessage `json:"enforced,omitempty"`
	Image      string          `json:"image,omitempty"`
	Exit       json.RawMessage `json:"exit,omitempty"`
}
