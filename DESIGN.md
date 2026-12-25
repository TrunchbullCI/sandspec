# Design

A declarative Go library for simulations that AI models act in. You declare the
world, who acts in it, what each part may touch, and how it is graded. The
library runs it, keeps the parts apart, and records what happened.

Status: v0. The module path (`example.com/simulation-go`) is a placeholder.

## The idea in one paragraph

A `Simulation` is a plain Go value. It has one **world**, one or more
**participants**, optional **services**, and a **grader**. The world implements
four methods. Its **mode** decides who waits for whom: in `TurnBased` the world
waits for the participants who are due; in `Dynamic` the world ticks whether or
not anyone has acted. The same world type works in both. Anything that is a
`Process` runs in its own sandbox; anything that is a Go function runs in your
program and is trusted.

## Public API

```go
type Simulation[A, O any] struct {
	Name, Version string

	Image   string   // OCI image for every process, ideally pinned by digest
	RootFS  string   // or a directory on the Linux machine
	Private []string // image paths no process sees unless its Access.Read lists them

	Mode         Mode              // TurnBased{...} or Dynamic{...}
	World        WorldSource[A, O] // InProcess(func) or InSandbox(Process)
	Services     []Process         // extra processes, reachable only through Access.Connect
	Participants []Participant
	Grader       Grader            // GradeFunc(func) or GradeProcess(Process)
	Limits       Limits            // defaults for every process
}

func (s Simulation[A, O]) Run(ctx context.Context, o Options) (*Result, error)
func (s Simulation[A, O]) Replay(ctx context.Context, log *Log) (*Attempt, error)

type World[A, O any] interface {
	Reset(Setup) (Status, error)          // clean state from a seed
	Observe(player string) (O, error)     // what this player may see now
	Check(player string, action A) error  // error text is the rejection the player gets
	Step(Step[A]) (Status, error)         // move the world
}

type Status struct {
	Due     []string // who acts next (turn-based only)
	Done    bool
	Outcome any      // recorded for the grader, never sent to a participant
}

type Process struct {
	Name    string
	Command []string
	Env     map[string]string
	Files   []File // placed in this process's sandbox and nobody else's
	Access  Access
	Limits  Limits
}

type Access struct {
	Read    []string // Private paths this process may see
	Write   []string // writable, size-capped, empty at the start of each attempt
	Connect []string // "host:port" or "<process>:port"; everything else is unreachable
}

type Limits struct {
	Memory    int64   // bytes, swap is always off
	CPUs      float64
	Processes int     // processes and threads
	Disk      int64   // bytes for each Write path; also counts against Memory
}

type Participant struct {
	Name         string
	Instructions string
	Agent        Agent // Script(...), Process{...} or Model{...}
}
```

### Modes

```go
type TurnBased struct {
	ActionTimeout time.Duration // per decision
	Retries       int           // more tries after an invalid action
	Missing       Missing       // Forfeit (default), NoOp or RepeatLast
	MaxSteps      int
}

type Dynamic struct {
	TickRate      int           // ticks per simulated second
	Duration      time.Duration // simulated time
	Clock         Clock         // WallClock{} (default) or Stepped{Latency: ...}
	DecideEvery   int           // ask for a new decision at most every N ticks
	ActionTimeout time.Duration
	Missing       Missing       // NoOp (default) or RepeatLast
}
```

`Status.Due` may name several players. They decide at the same time and none
sees another's action until the step. An invalid action never moves the world:
the player gets the reason and another try, until `Retries` runs out.

In dynamic mode a player has one decision in flight at a time. It gets the
newest observation, and its action is applied at the first tick after it
arrives. Until then `Missing` decides what the world sees.

| Clock | Time passes | Use it to measure |
| --- | --- | --- |
| `WallClock{}` | With real time | Decision quality and speed together |
| `Stepped{}` | Only when the world ticks; the world pauses while a player thinks | Decision quality alone. Deterministic, and as fast as the players |
| `Stepped{Latency: 300*time.Millisecond}` | As above, but every action lands 300 ms of simulated time late | Decision quality under the same reaction time for every model |

### Records and replay

Every attempt has a log: observations, actions, rejections, missed decisions,
the actions each step actually applied, the outcome and the grade. In stepped
time two runs with the same seed and players write identical logs.
`Replay` resets the world with the recorded seed, applies the recorded steps, and
fails if any observation or the outcome differs. It calls no participant, so it
also replays wall-clock runs exactly.

The log holds every player's observations and the seed. Treat it as private.

## Example: turn-based

Two players try to crack the same hidden code. Both guess at once each round.

```go
type Guess struct {
	Code string `json:"code" jsonschema:"four digits from 1 to 6, such as 1362"`
}

type View struct {
	Round   int     `json:"round"`
	History []Clue  `json:"history"` // this player's guesses only
}

type duel struct { /* secret, history, solved */ }

func (d *duel) Reset(s sim.Setup) (sim.Status, error) {
	*d = duel{players: s.Players, secret: newCode(s.Rand()), history: map[string][]Clue{}}
	return sim.Status{Due: d.players}, nil
}
func (d *duel) Observe(p string) (View, error) { return View{d.round, d.history[p]}, nil }
func (d *duel) Check(p string, g Guess) error {
	if !validCode(g.Code) {
		return errors.New("code must be four digits from 1 to 6")
	}
	return nil
}
func (d *duel) Step(s sim.Step[Guess]) (sim.Status, error) {
	d.round++
	for p, g := range s.Actions {
		d.record(p, g)
	}
	return sim.Status{Due: d.players, Done: d.solved(), Outcome: d.outcome()}, nil
}

var CodeDuel = sim.Simulation[Guess, View]{
	Name:  "code-duel",
	Image: "docker.io/library/python:3.13-alpine@sha256:...",
	Mode:  sim.TurnBased{ActionTimeout: 10 * time.Second, Retries: 2, MaxSteps: 10},
	World: sim.InProcess(func() sim.World[Guess, View] { return &duel{} }),
	Participants: []sim.Participant{
		{Name: "solver", Agent: sim.Process{
			Command: []string{"python3", "/agent/solver.py"},
			Files:   sim.Dir("/agent", agents), // an embed.FS
		}},
		{Name: "model", Agent: sim.Model{
			BaseURL: "https://api.example.com/v1", Name: "some-model", KeyEnv: "API_KEY",
		}, Instructions: "Crack the code before the other player."},
	},
	Grader: sim.GradeFunc(func(r sim.Record) (sim.Grade, error) {
		var o Outcome
		err := r.DecodeOutcome(&o)
		return sim.Grade{Pass: o.Winner == "model", Players: o.Scores}, err
	}),
}

result, err := CodeDuel.Run(ctx, sim.Options{Seed: 7, Attempts: 3})
```

## Example: dynamic

Rocks fall while the pilot thinks. The pilot sees the rocks on screen, not the
ones still to come. A sandboxed grader holds the pass mark.

```go
type Move struct {
	Dir int `json:"dir" jsonschema:"-1 left, 0 stay, 1 right"`
}

type Screen struct {
	Tick  int    `json:"tick"`
	Ship  int    `json:"ship"`
	Rocks []Rock `json:"rocks"`
}

func (f *field) Step(s sim.Step[Move]) (sim.Status, error) {
	if m, ok := s.Actions["pilot"]; ok { // absent when the pilot is late
		f.ship = clamp(f.ship+m.Dir, 0, width-1)
	}
	f.fall()
	return sim.Status{Done: f.hit(), Outcome: Flight{Ticks: s.Number}}, nil
}

var RockFall = sim.Simulation[Move, Screen]{
	Name:  "rock-fall",
	Image: "docker.io/library/python:3.13-alpine@sha256:...",
	Mode: sim.Dynamic{
		TickRate: 20,
		Duration: 15 * time.Second,
		Clock:    sim.WallClock{}, // or sim.Stepped{Latency: 300 * time.Millisecond}
		Missing:  sim.NoOp,
	},
	World: sim.InProcess(func() sim.World[Move, Screen] { return &field{} }),
	Participants: []sim.Participant{{Name: "pilot", Agent: sim.Process{
		Command: []string{"python3", "/agent/pilot.py"},
		Files:   sim.Dir("/agent", agents),
		Access:  sim.Access{Write: []string{"/tmp"}},
		Limits:  sim.Limits{Memory: 64 << 20, Processes: 8},
	}}},
	Grader: sim.GradeProcess(sim.Process{
		Command: []string{"python3", "/grader/grade.py"},
		Files:   sim.Dir("/grader", grader), // the pilot's sandbox never contains these
	}),
}
```

## How a process takes part

One JSON object per line. The library writes to stdin and reads stdout; stderr
is kept for diagnosis.

```text
-> {"type":"start","player":"pilot","players":["pilot"],"action_schema":{...}}
-> {"type":"observe","turn":1,"observation":{...}}
<- {"turn":1,"action":{"dir":-1}}
-> {"type":"observe","turn":2,"rejected":"dir must be -1, 0 or 1","observation":{...}}
```

An answer must repeat the turn number, so an answer to a turn that already
timed out is dropped instead of being used for the next one.

## Isolation

```mermaid
flowchart LR
  subgraph host["Your program (trusted)"]
    engine["Engine, in-process world, log"]
  end
  helper["simbox helper (root, Linux)"]
  subgraph boxes["One sandbox per process per attempt"]
    a["participant"]
    b["participant"]
    w["world or service"]
    g["grader, started after the others are gone"]
  end
  engine -- "JSON lines over stdio" --> helper
  helper --> a & b & w & g
```

`simbox` is a static binary built from this repository. The library starts it
directly on Linux and through `limactl shell` on a Mac, and talks to it over
stdio. When that connection closes, for any reason, it kills every sandbox it
started.

Each process gets new mount, PID, network, IPC, UTS and cgroup namespaces, a
read-only root, its own unprivileged user ID, no capabilities, no_new_privs, a
seccomp allowlist, and cgroup v2 limits on memory, processes and CPU. Landlock,
KVM, Docker and user namespaces are not used.

A sandbox has only a loopback interface. For each `Connect` entry the helper
listens inside the sandbox and forwards to that one destination. There is no
route, no DNS and no firewall rule to get wrong.

**Nothing is optional.** Before a process runs its first instruction, the helper
reads back what the kernel applied (`/proc/<pid>/status`, namespaces, mounts,
cgroup files). A missing protection stops the run with its name and the reason.
The engine checks the list again, so another backend can't quietly do less.
Results carry the list for every process.

## Seam for other backends

`sandbox.Backend` opens a `Session`; a session starts processes from a `Spec` and
reports what it enforced. gVisor or Firecracker would be another
implementation. Nothing in the engine knows about namespaces.

## Not in v0

Interactive terminals, file collection from a finished sandbox, concurrent
attempts, running processes as root inside a sandbox, streaming model calls,
and any backend other than the Linux one.
