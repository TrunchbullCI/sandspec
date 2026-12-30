// Command sandspec-cloud starts comparisons in a stack that is installed in your
// own cloud account, and collects their results. See deploy/README.md.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

const usage = `usage: sandspec-cloud <command> [flags]

  keys                    names of the model keys in the stack
  keys set NAME           add or replace one, such as ANTHROPIC_API_KEY; it asks
                          for the value, or reads it from a pipe
  keys remove NAME
  start [SCENARIO]        play the simulation in this folder, at its pushed commit
                          --agent PROGRAM=MODEL for each agent, --try NAME=SCRIPT
                          for a script without a model, --attempts 5 of each,
                          --parallel 3 at a time, --participant NAME, --ttl 1h
                          for each VM
  status [RUN]            recent runs, or one of them with the end of its log
  stop RUN                finished attempts are kept
  fetch RUN [--out DIR]   download the results folder
  remove [--results]      delete the stack and its keys, and with --results
                          everything that it ever saved

flags for all: --cloud aws|gcp (or SANDSPEC_CLOUD; aws by default)
               --stack sandspec (or SANDSPEC_STACK)
               --region for aws, --project for gcp, when it is not the usual one
It uses the aws or gcloud command and its sign-in. Never tested on either cloud yet.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

type list []string

func (l *list) String() string     { return strings.Join(*l, " ") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

type options struct {
	cloud, project, stack, region string
	participant, out              string
	agents, scripts               list
	attempts, parallel            int
	ttl                           time.Duration
	results                       bool
	where                         string // the flags that chose the installation
}

var errUsage = errors.New("wrong usage")

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "-help", "--help"}, args[0]) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	var o options
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.stack, "stack", os.Getenv("SANDSPEC_STACK"), "")
	fs.StringVar(&o.region, "region", "", "")
	fs.StringVar(&o.cloud, "cloud", cmp.Or(os.Getenv("SANDSPEC_CLOUD"), "aws"), "")
	fs.StringVar(&o.project, "project", "", "")
	fs.StringVar(&o.participant, "participant", "", "")
	fs.StringVar(&o.out, "out", "", "")
	fs.Var(&o.agents, "agent", "")
	fs.Var(&o.scripts, "try", "")
	fs.IntVar(&o.attempts, "attempts", 1, "")
	fs.IntVar(&o.parallel, "parallel", 1, "")
	fs.DurationVar(&o.ttl, "ttl", time.Hour, "")
	fs.BoolVar(&o.results, "results", false, "")
	var rest []string
	for left := args[1:]; ; { // flags may follow a name
		if err := fs.Parse(left); err != nil {
			fmt.Fprintf(stderr, "%v\n%s", err, usage)
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		rest, left = append(rest, fs.Arg(0)), fs.Args()[1:]
	}
	if o.stack == "" {
		o.stack = "sandspec"
	}
	fs.Visit(func(f *flag.Flag) {
		if slices.Contains([]string{"cloud", "project", "stack", "region"}, f.Name) {
			o.where += " --" + f.Name + " " + f.Value.String()
		}
	})
	a := &app{o: o, in: stdin, out: stdout, err: stderr}
	err := a.command(ctx, args[0], rest)
	if errors.Is(err, errUsage) {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

type app struct {
	o        options
	in       io.Reader
	out, err io.Writer
}

func (a *app) command(ctx context.Context, name string, rest []string) error {
	arguments := map[string][2]int{"keys": {0, 2}, "start": {0, 1}, "status": {0, 1}, "stop": {1, 1}, "fetch": {1, 1}, "remove": {0, 0}}
	n, ok := arguments[name]
	if !ok || len(rest) < n[0] || len(rest) > n[1] {
		return errUsage
	}
	if slices.Contains([]string{"status", "stop", "fetch"}, name) && len(rest) == 1 && !cloudjob.ValidID(rest[0]) {
		return fmt.Errorf("%q is not the name of a run", rest[0])
	}
	var job cloudjob.Job
	if name == "start" { // mistakes here need no account
		var err error
		if job, err = a.job(ctx, rest); err != nil {
			return err
		}
	}
	s, err := find(ctx, a.o)
	if err != nil {
		return err
	}
	switch name {
	case "keys":
		return a.keys(ctx, s, rest)
	case "start":
		return a.start(ctx, s, job)
	case "status":
		return a.status(ctx, s, rest)
	case "stop":
		n, err := s.stop(ctx, rest[0])
		if err == nil && n == 0 {
			err = fmt.Errorf("%s is not running", rest[0])
		}
		if err == nil {
			fmt.Fprintf(a.out, "stopping %s; finished attempts are kept\n", rest[0])
		}
		return err
	case "fetch":
		return a.fetch(ctx, s, rest[0])
	}
	return a.remove(ctx, s)
}

func (a *app) keys(ctx context.Context, s install, rest []string) error {
	if len(rest) == 1 || len(rest) == 2 && rest[0] != "set" && rest[0] != "remove" {
		return errUsage
	}
	value := ""
	if len(rest) == 2 {
		if err := cloudjob.CheckKeyName(rest[1]); err != nil {
			return err
		}
		if rest[0] == "set" {
			var err error
			if value, err = askSecret(a.in, a.err, rest[1]); err != nil {
				return err
			}
		}
	}
	keys, err := s.keys(ctx)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		names := []string{}
		for name := range keys {
			names = append(names, name)
		}
		slices.Sort(names)
		if len(names) == 0 {
			fmt.Fprintln(a.err, "the stack has no keys yet; add one with: sandspec-cloud keys set ANTHROPIC_API_KEY")
		}
		for _, name := range names {
			fmt.Fprintln(a.out, name)
		}
		return nil
	}
	if rest[0] == "set" {
		keys[rest[1]] = value
	} else if _, ok := keys[rest[1]]; !ok {
		return fmt.Errorf("the stack has no key %s", rest[1])
	} else {
		delete(keys, rest[1])
	}
	if err := s.saveKeys(ctx, keys); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "saved; the next comparison uses it")
	return nil
}

func (a *app) job(ctx context.Context, rest []string) (cloudjob.Job, error) {
	j := cloudjob.Job{Version: cloudjob.Version, Participant: a.o.participant, Agents: a.o.agents, Scripts: a.o.scripts,
		Attempts: a.o.attempts, Parallel: a.o.parallel, TTLSeconds: int(a.o.ttl.Seconds())}
	if len(rest) == 1 {
		j.Scenario = rest[0]
	}
	if len(j.Agents)+len(j.Scripts) == 0 {
		return j, errors.New("say who to compare, with --agent PROGRAM=MODEL or --try NAME=SCRIPT for each")
	}
	if err := locate(ctx, &j); err != nil {
		return j, err
	}
	j.ID = newID(j.Scenario, j.Repository, time.Now())
	return j, j.Validate()
}

var notInID = regexp.MustCompile("[^a-z0-9]+")

func newID(scenario, repository string, now time.Time) string {
	if scenario == "" {
		scenario = repository[strings.LastIndex(repository, "/")+1:]
	}
	name := notInID.ReplaceAllString(strings.ToLower(scenario), "-")
	name = strings.Trim(name[:min(20, len(name))], "-")
	var random [3]byte
	_, _ = rand.Read(random[:])
	return strings.TrimPrefix(name+"-"+now.UTC().Format("20060102-150405")+"-"+hex.EncodeToString(random[:]), "-")
}

func (a *app) start(ctx context.Context, s install, j cloudjob.Job) error {
	if err := s.start(ctx, j); err != nil {
		return err
	}
	fmt.Fprintf(a.out, `started %s
  %s at %s
  %d attempts, %d at a time

You can close this computer. Later:
  sandspec-cloud status %s%s
  sandspec-cloud fetch %s%s
`, j.ID, j.Repository, j.Commit[:12], j.Attempts*(len(j.Agents)+len(j.Scripts)), j.Parallel, j.ID, a.o.where, j.ID, a.o.where)
	return nil
}

// describe says how a run is. The runner cannot say that it died, so a status
// that claims it is at work needs a runner that exists.
func describe(st *cloudjob.Status, r *runnerState) string {
	alive := r != nil && r.State != ended
	switch {
	case st != nil && st.Finished != nil:
		return st.State
	case alive && st == nil:
		return cloudjob.Starting
	case alive:
		return st.State
	case r != nil && r.Reason != "":
		return "ended early: " + r.Reason
	case st == nil && r == nil:
		return "never started"
	}
	return "ended early"
}

func (a *app) status(ctx context.Context, s install, rest []string) error {
	runners, err := s.runners(ctx)
	if err != nil {
		return err
	}
	ids := rest
	if len(rest) == 0 {
		if ids, err = s.runs(ctx); err != nil {
			return err
		}
		ids = newest(ids)
		if len(ids) == 0 {
			fmt.Fprintln(a.err, "nothing has been started yet")
			return nil
		}
		ids = ids[:min(10, len(ids))]
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tSTATE\tATTEMPTS\tSTARTED")
	problem := ""
	for _, id := range ids {
		st, err := readStatus(ctx, s, id)
		if err != nil {
			return err
		}
		var r *runnerState
		if found, ok := runners[id]; ok {
			r = &found
		}
		if st == nil && r == nil && len(rest) == 1 {
			return fmt.Errorf("there is no run %s, or its runner never started", id)
		}
		attempts, started := "-", "-"
		if st != nil {
			attempts, started = fmt.Sprintf("%d of %d", st.Done, st.Planned), st.Started.Local().Format("2006-01-02 15:04")
			problem = st.Error
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", id, describe(st, r), attempts, started)
	}
	if err := w.Flush(); err != nil || len(rest) == 0 {
		return err
	}
	if problem != "" {
		fmt.Fprintf(a.out, "\nerror: %s\n", problem)
	}
	log, err := s.read(ctx, rest[0], "runner.log")
	if err != nil {
		return err
	}
	if lines := strings.Split(strings.TrimSpace(string(log)), "\n"); len(log) > 0 {
		fmt.Fprintf(a.out, "\n%s\n", strings.Join(lines[max(0, len(lines)-20):], "\n"))
	}
	return nil
}

func (a *app) fetch(ctx context.Context, s install, id string) error {
	st, err := readStatus(ctx, s, id)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("there is no run %s, or it has not begun", id)
	}
	dir := a.o.out
	if dir == "" {
		dir = filepath.Join("results", id)
	}
	if err := s.download(ctx, id, dir); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "result.json")); err != nil {
		return fmt.Errorf("%s has no results; see: sandspec-cloud status %s", id, id)
	}
	fmt.Fprintf(a.out, "%s: %d of %d attempts; results are in %s\n", st.State, st.Done, st.Planned, dir)
	if st.Finished == nil {
		fmt.Fprintln(a.out, "it is not over; fetch again later for the rest")
	}
	return nil
}

func (a *app) remove(ctx context.Context, s install) error {
	what, err := s.removal(a.o.results)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.err, "This ends running comparisons and deletes %s, %s.\nType %s to go on: ", a.o.stack, what, a.o.stack)
	if answer, err := readLine(a.in); err != nil || answer != a.o.stack {
		return errors.New("nothing was deleted")
	}
	fmt.Fprintln(a.err, "deleting; this takes a few minutes")
	if err := s.remove(ctx, a.o.results); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "deleted")
	return nil
}
