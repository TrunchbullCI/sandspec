// Package backend starts isolated processes. The simulation engine uses it
// through three small interfaces, so another isolation technology can replace
// the default Linux one.
package backend

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Names of the protections every sandbox must report. A backend that cannot
// provide one must fail Start and say why.
const (
	Filesystem   = "filesystem"
	Processes    = "processes"
	Network      = "network"
	IPC          = "ipc"
	Hostname     = "hostname"
	User         = "user"
	Capabilities = "capabilities"
	NoNewPrivs   = "no-new-privileges"
	Syscalls     = "syscalls"
	Memory       = "memory-limit"
	ProcessLimit = "process-limit"
	CPU          = "cpu-limit"
	Disk         = "disk-limit"
	Cleanup      = "cleanup"
)

// Required lists the protections that must all be in place before a process
// runs its first instruction.
func Required() []string {
	return []string{
		Filesystem, Processes, Network, IPC, Hostname, User, Capabilities,
		NoNewPrivs, Syscalls, Memory, ProcessLimit, CPU, Disk, Cleanup,
	}
}

// Backend opens sessions.
type Backend interface {
	Open(ctx context.Context) (Session, error)
}

// Session owns the processes it starts. Close ends all of them.
type Session interface {
	Start(ctx context.Context, spec Spec) (Process, error)
	Close() error
}

// Process is one running sandbox.
type Process interface {
	// Write sends data to standard input.
	io.Writer
	// CloseInput closes standard input.
	CloseInput() error
	// Output is standard output. It ends when the process does.
	Output() io.Reader
	// Diagnostics returns the end of standard error.
	Diagnostics() string
	// Enforced lists the protections confirmed for this process.
	Enforced() []Protection
	// Image is the resolved image, with its digest.
	Image() string
	// Done is closed when the process has exited.
	Done() <-chan struct{}
	// Exit describes how it ended. Only valid after Done.
	Exit() Exit
	// Stop kills the process and everything it started, and returns once
	// nothing is left.
	Stop(ctx context.Context) error
}

// Protection is one confirmed protection.
type Protection struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// Missing returns the required protections absent from got.
func Missing(got []Protection) []string {
	var missing []string
	for _, name := range Required() {
		if !slices.ContainsFunc(got, func(p Protection) bool { return p.Name == name }) {
			missing = append(missing, name)
		}
	}
	return missing
}

// UnavailableError reports a protection that could not be put in place.
type UnavailableError struct {
	Protection string
	Reason     string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("sandbox protection %q is unavailable: %s", e.Protection, e.Reason)
}

// Exit describes how a process ended.
type Exit struct {
	Code        int    `json:"code"`
	Signal      string `json:"signal,omitempty"`
	OutOfMemory bool   `json:"out_of_memory,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// Lost means the sandbox itself failed, so the exit says nothing about
	// the process.
	Lost bool `json:"lost,omitempty"`
}

func (e Exit) String() string {
	var parts []string
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	if e.OutOfMemory {
		parts = append(parts, "went over its memory limit")
	}
	if e.Signal != "" {
		parts = append(parts, "killed by "+e.Signal)
	} else if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("exited with code %d", e.Code))
	}
	return strings.Join(parts, ", ")
}

// Spec describes one process.
type Spec struct {
	Name    string            `json:"name"`
	Image   string            `json:"image,omitempty"`
	RootFS  string            `json:"rootfs,omitempty"`
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Files   []File            `json:"files,omitempty"`
	Hide    []string          `json:"hide,omitempty"`
	Write   []string          `json:"write,omitempty"`
	Connect []Endpoint        `json:"connect,omitempty"`
	Limits  Limits            `json:"limits"`
}

// File is placed in the sandbox before the process starts. It is read-only
// unless it is under a Write path.
type File struct {
	Path       string `json:"path"`
	Data       []byte `json:"data"`
	Executable bool   `json:"executable,omitempty"`
}

// Endpoint is one TCP destination the process may reach.
type Endpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Process is set when Host names another process in the same session.
	Process bool `json:"process,omitempty"`
}

// Limits caps what a process may use. All fields must be positive.
type Limits struct {
	Memory    int64   `json:"memory"`
	CPUs      float64 `json:"cpus"`
	Processes int     `json:"processes"`
	Disk      int64   `json:"disk"`
}
