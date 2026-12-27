// Package cli turns a declaration into a command line program:
//
//	func main() { cli.Main(Shop) }
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

const usage = `usage: %s <command> [flags]

  check                      find mistakes without running anything
  up                         create a host, build the sandbox, start and verify it
  run --as USER -- COMMAND   run a command as an agent; --root runs it as root
  run                        run the declared harness; it spends money on your key
  reset                      go back to a clean copy; this clears the logs
  logs [-f] [--network]      what agents printed, or what they tried to reach
  open PORT                  open a port of the sandbox on this computer until
                             Ctrl-C; the port has to be in Network.Open
  fetch PATH DIR             copy files into DIR
  down                       remove the sandbox and its host
  sim [NAME]                 play a scenario on a host of its own, then remove it
                             and exit with 1 unless every attempt passed;
                             --try SCRIPT runs a script instead of the agents,
                             --attempts 3, --keep to keep the sandbox,
                             --out DIR for logs and what harnesses printed
  list                       sandboxes that this tool created
  down --all                 remove all of them

flags for all: --host fly|aws|gcp|lima|ssh:USER@HOST (or SIMBOX_HOST; fly by default)
               --region, for aws and gcp too when it is not the default one;
               for gcp it is a zone such as us-central1-a
flags for up:  --ttl 1h, --region iad, --size shared-cpu-2x, --memory 2048 (fly),
               --throwaway (needed for ssh: setup runs as root there)
`

// Main runs the command line of one sandbox and its scenarios, and exits.
func Main(s *sandbox.Sandbox, scenarios ...sim.Scenario) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := Run(ctx, s, os.Args[1:], os.Stdout, os.Stderr, scenarios...)
	stop()
	os.Exit(code)
}

type app struct {
	s        *sandbox.Sandbox
	out, err io.Writer
	provider host.Provider
}

// Run runs one command and returns the exit code: 0 for success, 1 for a
// failure, 2 for wrong usage, or that of a command run in the sandbox. Without
// a sandbox only list and "down --all" work.
func Run(ctx context.Context, s *sandbox.Sandbox, args []string, stdout, stderr io.Writer, scenarios ...sim.Scenario) int {
	a := &app{s: s, out: stdout, err: stderr}
	wrong := func(err error) int {
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		fmt.Fprintf(stderr, usage, cmp.Or(program(s), "simbox"))
		return 2
	}
	if len(args) == 0 {
		return wrong(nil)
	}
	command := args[0]
	if slices.Contains([]string{"help", "-h", "-help", "--help"}, command) {
		fmt.Fprintf(stdout, usage, cmp.Or(program(s), "simbox"))
		return 0
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	where := fs.String("host", cmp.Or(os.Getenv("SIMBOX_HOST"), "fly"), "")
	throwaway := fs.Bool("throwaway", os.Getenv("SIMBOX_THROWAWAY") == "1", "")
	region, size, memory := fs.String("region", "", ""), fs.String("size", "", ""), fs.Int("memory", 0, "")
	ttl := fs.Duration("ttl", time.Hour, "")
	all := fs.Bool("all", false, "")
	user, root := fs.String("as", "", ""), fs.Bool("root", false, "")
	dir, timeout := fs.String("dir", "", ""), fs.Duration("timeout", 0, "")
	harness := fs.String("harness", "", "")
	attempts, keep, outDir, try := fs.Int("attempts", 1, ""), fs.Bool("keep", false, ""), fs.String("out", "", ""), fs.String("try", "", "")
	follow, network, asJSON := fs.Bool("f", false, ""), fs.Bool("network", false, ""), fs.Bool("json", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return wrong(nil)
		}
		return wrong(err)
	}
	rest := fs.Args()
	// Flags may follow a name, except where the rest is a command to run.
	if command != "run" {
		for i := 0; i < len(rest); i++ {
			if strings.HasPrefix(rest[i], "-") {
				if err := fs.Parse(rest[i:]); err != nil {
					return wrong(err)
				}
				rest = append(slices.Clone(rest[:i]), fs.Args()...)
				i--
			}
		}
	}
	kind, target, _ := strings.Cut(*where, ":")
	switch kind {
	case "fly":
		a.provider = host.Fly{Region: *region, Size: *size, Memory: *memory}
	case "aws":
		a.provider = host.AWS{Region: *region, Size: *size}
	case "gcp":
		a.provider = host.GCP{Zone: *region, Size: *size}
	case "lima":
		a.provider = host.Lima{Instance: target}
	case "ssh":
		a.provider = host.SSH{Target: target, Throwaway: *throwaway}
	default:
		return wrong(fmt.Errorf("unknown host %q", *where))
	}
	if *memory != 0 && kind != "fly" {
		return wrong(errors.New("--memory is for fly; on other hosts the size decides"))
	}
	fail := func(err error) int {
		if err == nil {
			return 0
		}
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	switch {
	case command == "list":
		return fail(a.list(ctx))
	case command == "down" && *all:
		return fail(a.downAll(ctx))
	case s == nil:
		return wrong(nil)
	case !slices.Contains([]string{"run", "fetch", "open", "sim"}, command) && len(rest) > 0:
		return wrong(fmt.Errorf("unexpected argument %q", rest[0]))
	}
	switch command {
	case "check":
		if err := s.Check(); err != nil {
			fmt.Fprintf(stderr, "the declaration has mistakes:\n%v\n", err)
			return 1
		}
		for _, x := range scenarios {
			if err := x.Validate(); err != nil {
				return fail(err)
			}
		}
		fmt.Fprintln(stdout, "the declaration is fine")
		return 0
	case "up":
		return fail(a.up(ctx, *ttl))
	case "down":
		if err := a.provider.Destroy(ctx, s.Name()); err != nil {
			return fail(err)
		}
		a.say("removed " + s.Name())
		return 0
	case "fetch":
		if len(rest) != 2 {
			return wrong(errors.New("fetch needs a path in the sandbox and a directory here"))
		}
		return fail(a.with(ctx, func(l *sandbox.Live) error {
			err := l.Fetch(ctx, rest[0], rest[1])
			if err == nil {
				a.say("copied " + rest[0] + " into " + rest[1])
			}
			return err
		}))
	case "open":
		port := 0
		if len(rest) == 1 {
			port, _ = strconv.Atoi(rest[0])
		}
		if port < 1 || port > 65535 {
			return wrong(errors.New("open needs a port of the sandbox"))
		}
		return fail(a.with(ctx, func(l *sandbox.Live) error { return a.open(ctx, l, port) }))
	case "sim":
		return fail(a.play(ctx, scenarios, rest, playOptions{*attempts, *ttl, *keep, *outDir, *try}))
	case "reset":
		return fail(a.with(ctx, func(l *sandbox.Live) error {
			if err := l.Reset(ctx); err != nil {
				return err
			}
			a.report(l)
			return nil
		}))
	case "logs":
		return fail(a.with(ctx, func(l *sandbox.Live) error { return a.logs(ctx, l, *follow, *network, *asJSON) }))
	case "run":
		if len(rest) > 0 && (*user == "") == !*root {
			return wrong(errors.New("say who runs the command with --as USER, or --root"))
		}
		if len(rest) == 0 && (*user != "" || *root) {
			return wrong(errors.New("there is no command after --"))
		}
		code := 0
		err := a.with(ctx, func(l *sandbox.Live) error {
			if len(rest) == 0 {
				return a.harness(ctx, l, *harness, *asJSON)
			}
			r, err := l.Run(ctx, sandbox.Cmd{User: *user, Args: rest, Dir: *dir, Timeout: *timeout, Stdin: input(), Stdout: stdout, Stderr: stderr})
			code = r.Exit.Code
			if err == nil && (r.Exit.Signal != "" || r.Exit.Reason != "") {
				fmt.Fprintln(stderr, r.Exit)
				code = max(code, 1)
			}
			return err
		})
		if err != nil {
			return fail(err)
		}
		return code
	}
	return wrong(fmt.Errorf("unknown command %q", command))
}

func program(s *sandbox.Sandbox) string {
	if s == nil {
		return ""
	}
	return "go run ."
}

// input is standard input when something is piped into it.
func input() io.Reader {
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice == 0 {
		return os.Stdin
	}
	return nil
}

func (a *app) say(text string) { fmt.Fprintln(a.err, text) }

func (a *app) up(ctx context.Context, ttl time.Duration) error {
	if err := a.s.Check(); err != nil {
		return fmt.Errorf("the declaration has mistakes:\n%w", err)
	}
	if err := a.s.CheckKeys(); err != nil {
		return err
	}
	began := time.Now()
	vm, err := a.provider.Create(ctx, a.s.Name(), ttl, a.say)
	if err != nil {
		return err
	}
	created := time.Since(began)
	l, err := a.s.Up(ctx, vm, sandbox.Options{TTL: ttl, Progress: a.say})
	if err != nil {
		return fmt.Errorf("%w\nthe host is still there for another try; \"down\" removes it", err)
	}
	defer l.Close()
	until := time.Now().Add(ttl)
	// A host that was already there keeps its own expiry.
	if all, err := a.provider.List(ctx); err == nil {
		for _, e := range all {
			if e.Name == a.s.Name() && !e.Expires.IsZero() && e.Expires.Before(until) {
				until = e.Expires
			}
		}
	}
	fmt.Fprintf(a.out, "%s is ready on %s until %s (host %s, total %s)\n", a.s.Name(), vm,
		until.Format("15:04 MST"), round(created), round(time.Since(began)))
	a.report(l)
	return nil
}

func round(d time.Duration) time.Duration { return d.Round(10 * time.Millisecond) }

func (a *app) report(l *sandbox.Live) {
	r := l.Report()
	fmt.Fprintf(a.out, "built %d layers in %s, booted in %s, verified in %s\nbase %s, %s\n", r.Built, round(r.Build), round(r.Boot), round(r.Verify), r.Base, r.Arch)
	for _, p := range r.Limits {
		fmt.Fprintf(a.out, "  %-14s %s\n", p.Name, p.Detail)
	}
	for _, n := range r.Notices {
		fmt.Fprintln(a.out, "note:", n)
	}
}

func (a *app) with(ctx context.Context, f func(*sandbox.Live) error) error {
	vm, err := a.provider.Find(ctx, a.s.Name())
	if err != nil {
		return err
	}
	l, err := a.s.Attach(ctx, vm)
	if err != nil {
		return err
	}
	defer l.Close()
	return f(l)
}

func (a *app) logs(ctx context.Context, l *sandbox.Live, follow, network, asJSON bool) error {
	enc := json.NewEncoder(a.out)
	if network {
		show := func(c sandbox.Connection) {
			if asJSON {
				_ = enc.Encode(c.Connection)
				return
			}
			fmt.Fprintln(a.out, c)
		}
		if follow {
			return l.FollowConnections(ctx, show)
		}
		list, err := l.Connections(ctx)
		for _, c := range list {
			show(c)
		}
		return err
	}
	return l.Transcript(ctx, follow, func(e sandbox.RunEvent) {
		if asJSON {
			_ = enc.Encode(e)
			return
		}
		fmt.Fprint(a.out, line(e))
	})
}

// open forwards a port on this computer's loopback address to the sandbox.
func (a *app) open(ctx context.Context, l *sandbox.Live, port int) error {
	first, err := l.Dial(ctx, port)
	if err != nil {
		return err
	}
	first.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { listener.Close() })()
	fmt.Fprintf(a.out, "port %d of %s is at http://%s until Ctrl-C\n", port, a.s.Name(), listener.Addr())
	for {
		here, err := listener.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		go func() {
			defer here.Close()
			there, err := l.Dial(ctx, port)
			if err != nil {
				a.say(err.Error())
				return
			}
			defer there.Close()
			go func() {
				_, _ = io.Copy(there, here)
				if c, ok := there.(interface{ CloseWrite() error }); ok {
					_ = c.CloseWrite()
				} else {
					there.Close()
				}
			}()
			_, _ = io.Copy(here, there)
		}()
	}
}

func line(e sandbox.RunEvent) string {
	switch at := e.Time.UTC().Format("15:04:05"); {
	case e.Start != nil:
		return fmt.Sprintf("%s [%d] %s $ %s\n", at, e.Run, e.User, strings.Join(e.Start, " "))
	case e.Exit != nil:
		return fmt.Sprintf("%s [%d] %s\n", at, e.Run, e.Exit)
	}
	return e.Out + e.Err
}

func (a *app) harness(ctx context.Context, l *sandbox.Live, name string, asJSON bool) error {
	r, err := l.RunHarness(ctx, name, a.err)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(a.out).Encode(map[string]any{
			"summary": r.Summary, "exit": r.Exit, "requests": r.Requests, "seconds": r.Duration.Seconds(),
		})
	}
	fmt.Fprintf(a.out, "%s\n\n%s\n", r.Text, harnessCost(r))
	if !r.Done {
		return fmt.Errorf("the harness did not finish: %s", r.Error)
	}
	return nil
}

func harnessCost(r sandbox.HarnessResult) string {
	text := fmt.Sprintf("%s in %s, %d requests, %d tokens in, %d out", r.Exit, round(r.Duration), r.Requests, r.InputTokens, r.OutputTokens)
	if r.CostUSD > 0 {
		text += fmt.Sprintf(", about $%.2f by its own estimate", r.CostUSD)
	}
	return text
}

func (a *app) list(ctx context.Context) error {
	all, err := a.provider.List(ctx)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Fprintf(a.out, "no sandboxes on %s\n", a.provider.Name())
		return nil
	}
	slices.SortFunc(all, func(x, y host.Entry) int { return strings.Compare(x.Name, y.Name) })
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tHOST\tID\tSTATE\tEXPIRES")
	for _, e := range all {
		expires := "-"
		if !e.Expires.IsZero() {
			expires = "in " + time.Until(e.Expires).Round(time.Minute).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", e.Name, e.Provider, e.ID, e.State, expires)
	}
	return w.Flush()
}

func (a *app) downAll(ctx context.Context) error {
	all, err := a.provider.List(ctx)
	if err != nil {
		return err
	}
	for _, e := range all {
		if err := a.provider.Destroy(ctx, e.Name); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "removed", e.Name)
	}
	if c, ok := a.provider.(host.Cleaner); ok {
		return c.Clean(ctx)
	}
	return nil
}

type playOptions struct {
	attempts int
	ttl      time.Duration
	keep     bool
	out, try string
}

// play runs one scenario. Its sandbox gets a host of its own unless one with
// the same name is up already.
func (a *app) play(ctx context.Context, scenarios []sim.Scenario, args []string, o playOptions) (err error) {
	var names []string
	at := -1
	for i, s := range scenarios {
		names = append(names, s.Name)
		if len(args) == 1 && args[0] == s.Name || len(args) == 0 && len(scenarios) == 1 {
			at = i
		}
	}
	if at < 0 {
		return fmt.Errorf("name one scenario: %s", strings.Join(names, ", "))
	}
	s := scenarios[at]
	if err := errors.Join(s.Validate(), s.Sandbox.CheckKeys()); err != nil {
		return err
	}
	options := sim.Options{Attempts: o.attempts, Keep: o.keep, Agents: map[string]sim.Agent{}}
	for _, p := range s.Participants {
		if o.try != "" {
			options.Agents[p.Name] = once(o.try)
			continue
		}
		if m, ok := p.Agent.(sim.Model); ok && (m.BaseURL == "" || m.Name == "") {
			return fmt.Errorf("participant %q: Model needs BaseURL and Name", p.Name)
		} else if ok && m.KeyEnv != "" && os.Getenv(m.KeyEnv) == "" {
			return fmt.Errorf("participant %q: the environment variable %s is not set", p.Name, m.KeyEnv)
		}
	}
	vm, err := a.provider.Create(ctx, s.Sandbox.Name(), o.ttl, a.say)
	if err != nil {
		return err
	}
	if _, owns := a.provider.(host.Cleaner); owns && !o.keep {
		defer func() {
			err = errors.Join(err, a.provider.Destroy(context.WithoutCancel(ctx), s.Sandbox.Name()))
		}()
	}
	result, err := s.Run(ctx, vm, options, sandbox.Options{TTL: o.ttl, Progress: a.say})
	if result == nil {
		return err
	}
	out := cmp.Or(o.out, filepath.Join("results", s.Name+"-"+time.Now().Format("20060102-150405")))
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	passed := 0
	for _, t := range result.Attempts {
		verdict := "broke"
		if t.Grade != nil {
			verdict = fmt.Sprintf("failed, score %.2f", t.Grade.Score)
			if t.Grade.Pass {
				passed++
				verdict = fmt.Sprintf("passed, score %.2f", t.Grade.Score)
			}
			if t.Grade.Notes != "" {
				verdict += " (" + t.Grade.Notes + ")"
			}
		}
		fmt.Fprintf(a.out, "attempt %d: %s, %d steps in %s\n", t.Number, verdict, t.Steps, round(t.Duration))
		if o.try != "" {
			for _, e := range t.Transcript {
				fmt.Fprint(a.out, line(e))
			}
		}
		for name, p := range t.Players {
			if p.Usage != nil {
				fmt.Fprintf(a.out, "  %s: %d requests, %d tokens in, %d out\n", name, p.Usage.Requests, p.Usage.InputTokens, p.Usage.OutputTokens)
			}
		}
		for name, h := range t.Harnesses {
			fmt.Fprintf(a.out, "  %s: %s", name, harnessCost(h))
			if !h.Done {
				fmt.Fprintf(a.out, "; it did not finish: %s", h.Error)
			}
			fmt.Fprintln(a.out)
		}
		if err := save(out, t); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.out, "%s: %d of %d passed; logs are in %s\n", s.Name, passed, len(result.Attempts), out)
	if err == nil && passed < len(result.Attempts) {
		err = errNotPassed
	}
	return err
}

var errNotPassed = errors.New("not every attempt passed")

// once is an agent that runs one script. It shows whether a scenario can be
// solved, or cheated, without paying for a model.
func once(script string) sim.Agent {
	return sim.Script(func() func(sim.Screen) (sim.Command, error) {
		ran := false
		return func(s sim.Screen) (sim.Command, error) {
			if ran {
				return sim.Command{Done: !s.Running}, nil
			}
			ran = true
			return sim.Command{Run: script}, nil
		}
	})
}

// save writes down an attempt before its sandbox is gone.
func save(dir string, t sim.Attempt) error {
	write := func(name string, f func(io.Writer) error) error {
		file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("attempt-%d%s", t.Number, name)), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		return errors.Join(f(file), file.Close())
	}
	errs := []error{write(".jsonl", func(w io.Writer) error {
		if t.Log == nil {
			return nil
		}
		_, err := t.Log.WriteTo(w)
		return err
	}), write("-network.log", func(w io.Writer) error {
		for _, c := range t.Connections {
			if _, err := fmt.Fprintln(w, c); err != nil {
				return err
			}
		}
		return nil
	}), write("-transcript.log", func(w io.Writer) error {
		for _, e := range t.Transcript {
			if _, err := io.WriteString(w, line(e)); err != nil {
				return err
			}
		}
		return nil
	})}
	for name, h := range t.Harnesses {
		errs = append(errs, write("-"+name+".jsonl", func(w io.Writer) error { _, err := w.Write(h.Output); return err }))
		if len(h.Stderr) > 0 {
			errs = append(errs, write("-"+name+".err", func(w io.Writer) error { _, err := w.Write(h.Stderr); return err }))
		}
	}
	return errors.Join(errs...)
}
