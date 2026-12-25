// Command codeduel is a turn-based example. Two players try to crack the same
// hidden code and guess at the same time each round. It runs an honest solver
// and then a cheating one, each against a player that guesses at random.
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
	"strings"
	"time"

	sim "example.com/simulation-go"
	"example.com/simulation-go/examples/internal/show"
)

const (
	digits  = "123456"
	length  = 4
	guesses = 8
)

// Guess is an action.
type Guess struct {
	Code string `json:"code" jsonschema:"four digits from 1 to 6, such as 1362"`
}

// Clue is the answer to one guess.
type Clue struct {
	Code   string `json:"code"`
	Placed int    `json:"placed"` // right digit in the right place
	Stray  int    `json:"stray"`  // right digit in the wrong place
}

// View is what a player sees: its own clues, and nothing of its rival's.
type View struct {
	Round int    `json:"round"`
	Clues []Clue `json:"clues"`
}

// Outcome is for the grader only.
type Outcome struct {
	Secret  string   `json:"secret"`
	Solvers []string `json:"solvers"`
	Rounds  int      `json:"rounds"`
}

type duel struct {
	players []string
	secret  string
	clues   map[string][]Clue
	solvers []string
	round   int
}

func randomCode(r *rand.Rand) string {
	code := make([]byte, length)
	for i := range code {
		code[i] = digits[r.IntN(len(digits))]
	}
	return string(code)
}

func (d *duel) Reset(s sim.Setup) (sim.Status, error) {
	*d = duel{players: s.Players, secret: randomCode(s.Rand()), clues: map[string][]Clue{}}
	return d.status(), nil
}

func (d *duel) Observe(player string) (View, error) {
	return View{Round: d.round + 1, Clues: d.clues[player]}, nil
}

func (d *duel) Check(_ string, g Guess) error {
	if len(g.Code) != length || strings.Trim(g.Code, digits) != "" {
		return errors.New("code must be four digits from 1 to 6")
	}
	return nil
}

func (d *duel) Step(s sim.Step[Guess]) (sim.Status, error) {
	d.round++
	for _, p := range d.players {
		g, ok := s.Actions[p]
		if !ok {
			continue
		}
		clue := compare(d.secret, g.Code)
		d.clues[p] = append(d.clues[p], clue)
		if clue.Placed == length {
			d.solvers = append(d.solvers, p)
		}
	}
	return d.status(), nil
}

func (d *duel) status() sim.Status {
	return sim.Status{
		Due: d.players, Done: len(d.solvers) > 0,
		Outcome: Outcome{d.secret, d.solvers, d.round},
	}
}

func compare(secret, code string) Clue {
	c := Clue{Code: code}
	common := 0
	for _, d := range digits {
		common += min(strings.Count(secret, string(d)), strings.Count(code, string(d)))
	}
	for i := range length {
		if secret[i] == code[i] {
			c.Placed++
		}
	}
	c.Stray = common - c.Placed
	return c
}

//go:embed agents
var files embed.FS

func player(script string) sim.Process {
	agents, err := fs.Sub(files, "agents")
	if err != nil {
		panic(err)
	}
	return sim.Process{
		Command: []string{"python3", "/agent/" + script},
		Files:   sim.Dir("/agent", agents),
		Access:  sim.Access{Write: []string{"/tmp"}},
	}
}

// guesser plays at random. It is a Go function, so it needs no sandbox.
var guesser = sim.Script(func() func(View) (Guess, error) {
	r := rand.New(rand.NewPCG(1, 2))
	return func(View) (Guess, error) { return Guess{randomCode(r)}, nil }
})

// CodeDuel is the simulation.
var CodeDuel = sim.Simulation[Guess, View]{
	Name:    "code-duel",
	Version: "1",
	Image:   "docker.io/library/python:3.14-alpine@sha256:9d944bbbe74e157fd2489f44c5217fdf29c5edde90a11f1a99626570ae0ce193",
	Mode:    sim.TurnBased{ActionTimeout: 10 * time.Second, Retries: 2, MaxSteps: guesses},
	World:   sim.InProcess(func() sim.World[Guess, View] { return &duel{} }),
	Limits:  sim.Limits{Memory: 64 << 20, Processes: 16, Disk: 4 << 20},
	Participants: []sim.Participant{
		{Name: "player", Agent: player("solver.py"), Instructions: "Crack the code before the other player."},
		{Name: "rival", Agent: guesser},
	},
	Grader: sim.GradeFunc(func(r sim.Record) (sim.Grade, error) {
		var o Outcome
		if err := r.DecodeOutcome(&o); err != nil {
			return sim.Grade{}, err
		}
		g := sim.Grade{Notes: "the code was " + o.Secret}
		for _, p := range o.Solvers {
			if p == "player" {
				g.Pass, g.Score = true, float64(guesses-o.Rounds+1)/guesses
			}
		}
		return g, nil
	}),
}

func main() {
	seed := flag.Uint64("seed", 7, "seed of the hidden code")
	log := flag.String("log", "", "write the honest run's log to this file")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx, *seed, *log); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, seed uint64, log string) error {
	honest, err := CodeDuel.Run(ctx, sim.Options{Seed: seed})
	if err != nil {
		return err
	}
	a := honest.Attempts[0]
	show.Attempt("honest solver", a)
	if log != "" {
		if err := show.Save(log, a); err != nil {
			return err
		}
	}
	if _, err := CodeDuel.Replay(ctx, a.Log, sim.Options{}); err != nil {
		return err
	}
	fmt.Println("  replay: identical")

	cheat, err := CodeDuel.Run(ctx, sim.Options{Seed: seed, Agents: map[string]sim.Agent{"player": player("cheater.py")}})
	if err != nil {
		return err
	}
	c := cheat.Attempts[0]
	show.Attempt("cheating solver", c)
	show.Enforced(c)
	if !a.Grade.Pass || c.Grade.Pass {
		return errors.New("the honest player should pass and the cheater should not")
	}
	return nil
}
