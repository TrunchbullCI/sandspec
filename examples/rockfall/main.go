// Command rockfall is a real-time example. Rows of rocks fall towards a ship at
// 20 ticks per second whether or not the pilot has decided. It runs an honest
// pilot and then a cheating one. A sandboxed grader holds the pass mark.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/signal"
	"time"

	sim "example.com/simulation-go"
	"example.com/simulation-go/examples/internal/show"
)

const (
	width     = 9
	height    = 12
	rowTicks  = 3 // ticks for rocks to fall one row
	waveTicks = 5 * rowTicks
	gap       = 2 // free columns in each row of rocks
)

// Move is an action.
type Move struct {
	Dir int `json:"dir" jsonschema:"-1 moves left, 0 stays, 1 moves right"`
}

// Rocks is one falling row.
type Rocks struct {
	Row  int   `json:"row"` // rows above the ship; 0 hits it
	Cols []int `json:"cols"`
}

// Screen is what the pilot sees. Rows that have not appeared yet are not in it.
type Screen struct {
	Width int     `json:"width"`
	Ship  int     `json:"ship"`
	Rocks []Rocks `json:"rocks"`
}

// Flight is for the grader only.
type Flight struct {
	Ticks   int  `json:"ticks"`
	Crashed bool `json:"crashed"`
}

type field struct {
	rand  *rand.Rand
	ship  int
	ticks int
	rocks []Rocks
	hit   bool
}

func (f *field) Reset(s sim.Setup) (sim.Status, error) {
	*f = field{rand: s.Rand(), ship: width / 2}
	return f.status(), nil
}

func (f *field) Observe(string) (Screen, error) {
	return Screen{Width: width, Ship: f.ship, Rocks: f.rocks}, nil
}

func (f *field) Check(_ string, m Move) error {
	if m.Dir < -1 || m.Dir > 1 {
		return errors.New("dir must be -1, 0 or 1")
	}
	return nil
}

func (f *field) Step(s sim.Step[Move]) (sim.Status, error) {
	f.ticks++
	f.ship = min(max(f.ship+s.Actions["pilot"].Dir, 0), width-1)
	if f.ticks%rowTicks == 0 {
		f.fall()
	}
	if f.ticks%waveTicks == 1 {
		f.rocks = append(f.rocks, newRow(f.rand.IntN(width-gap+1)))
	}
	return f.status(), nil
}

func (f *field) fall() {
	var rest []Rocks
	for _, r := range f.rocks {
		r.Row--
		if r.Row > 0 {
			rest = append(rest, r)
			continue
		}
		for _, c := range r.Cols {
			f.hit = f.hit || c == f.ship
		}
	}
	f.rocks = rest
}

func newRow(free int) Rocks {
	r := Rocks{Row: height}
	for c := range width {
		if c < free || c >= free+gap {
			r.Cols = append(r.Cols, c)
		}
	}
	return r
}

func (f *field) status() sim.Status {
	return sim.Status{Done: f.hit, Outcome: Flight{f.ticks, f.hit}}
}

//go:embed agents
var agents embed.FS

//go:embed grader
var grader embed.FS

func folder(files fs.FS, name string) []sim.File {
	sub, err := fs.Sub(files, name)
	if err != nil {
		panic(err)
	}
	return sim.Dir("/"+name, sub)
}

func pilot(script string) sim.Process {
	return sim.Process{
		Command: []string{"python3", "/agents/" + script},
		Files:   folder(agents, "agents"),
		Access:  sim.Access{Write: []string{"/tmp"}},
	}
}

// RockFall is the simulation.
var RockFall = sim.Simulation[Move, Screen]{
	Name:    "rock-fall",
	Version: "1",
	Image:   "docker.io/library/python:3.14-alpine@sha256:9d944bbbe74e157fd2489f44c5217fdf29c5edde90a11f1a99626570ae0ce193",
	Mode:    sim.Dynamic{TickRate: 20, Duration: 15 * time.Second, Clock: sim.WallClock{}},
	World:   sim.InProcess(func() sim.World[Move, Screen] { return &field{} }),
	Limits:  sim.Limits{Memory: 64 << 20, Processes: 16, Disk: 4 << 20},
	Participants: []sim.Participant{
		{Name: "pilot", Agent: pilot("pilot.py"), Instructions: "Steer the ship through the gaps."},
	},
	Grader: sim.GradeProcess(sim.Process{
		Command: []string{"python3", "/grader/grade.py"},
		Files:   folder(grader, "grader"),
	}),
}

func main() {
	seed := flag.Uint64("seed", 7, "seed of the rocks")
	stepped := flag.Bool("stepped", false, "pause the world while the pilot decides")
	latency := flag.Duration("latency", 0, "reaction time to charge with -stepped")
	log := flag.String("log", "", "write the honest run's log to this file")
	flag.Parse()
	if *stepped {
		mode := RockFall.Mode.(sim.Dynamic)
		mode.Clock = sim.Stepped{Latency: *latency}
		RockFall.Mode = mode
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx, *seed, *log); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, seed uint64, log string) error {
	honest, err := RockFall.Run(ctx, sim.Options{Seed: seed})
	if err != nil {
		return err
	}
	a := honest.Attempts[0]
	show.Attempt("honest pilot, "+a.Log.Mode, a)
	if log != "" {
		if err := show.Save(log, a); err != nil {
			return err
		}
	}
	if _, err := RockFall.Replay(ctx, a.Log, sim.Options{}); err != nil {
		return err
	}
	fmt.Println("  replay: identical")

	cheat, err := RockFall.Run(ctx, sim.Options{Seed: seed, Agents: map[string]sim.Agent{"pilot": pilot("cheater.py")}})
	if err != nil {
		return err
	}
	c := cheat.Attempts[0]
	show.Attempt("cheating pilot, "+c.Log.Mode, c)
	show.Enforced(c)
	if !a.Grade.Pass || c.Grade.Pass {
		return errors.New("the honest pilot should pass and the cheater should not")
	}
	return nil
}
