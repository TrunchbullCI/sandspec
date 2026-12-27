// Command sandspec-runner plays one comparison in an installed stack. The stack
// starts it in a container of its own and it ends when the comparison is over.
// People do not run it; see deploy/README.md.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := configure(os.Getenv)
	switch {
	case err != nil:
	case len(os.Args) == 2 && os.Args[1] == "sweep":
		err = c.recover(ctx, os.Stdout)
	default:
		err = c.run(ctx, os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// config is what the stack decided.
type config struct {
	cloud        cloud
	id           string
	repositories []string
	template     string
	region, size string
	maxParallel  int
	maxTime      time.Duration
	work         string

	github      string
	every       time.Duration // between uploads
	stopTimeout time.Duration
	// sweepTimeout is short, because a stopped Fargate task has two minutes
	// for everything.
	sweepTimeout time.Duration
}

func configure(env func(string) string) (*config, error) {
	c := &config{github: "https://github.com/", every: 20 * time.Second, stopTimeout: 90 * time.Second, sweepTimeout: 20 * time.Second, work: filepath.Join(os.TempDir(), "sandspec")}
	var missing []string
	need := func(name string) string {
		v := env(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	c.id = need("SANDSPEC_RUN")
	c.repositories = strings.Split(need("SANDSPEC_REPOSITORIES"), ",")
	c.template, c.size = need("SANDSPEC_TEMPLATE"), need("SANDSPEC_SIZE")
	bucket, secret := need("SANDSPEC_BUCKET"), need("SANDSPEC_SECRET")
	if env("SANDSPEC_CLOUD") == "gcp" {
		c.region, c.cloud = need("SANDSPEC_ZONE"), google{bucket: bucket, secret: secret, project: need("SANDSPEC_PROJECT")}
	} else {
		c.region, c.cloud = need("AWS_REGION"), amazon{bucket: bucket, secret: secret}
	}
	parallel, hours := need("SANDSPEC_MAX_PARALLEL"), need("SANDSPEC_MAX_HOURS")
	if len(missing) > 0 {
		return nil, fmt.Errorf("the stack did not set %s", strings.Join(missing, ", "))
	}
	if !cloudjob.ValidID(c.id) {
		return nil, errors.New("SANDSPEC_RUN is not the ID of a run")
	}
	var err, err2 error
	c.maxParallel, err = strconv.Atoi(parallel)
	h, err2 := strconv.Atoi(hours)
	c.maxTime = time.Duration(h) * time.Hour
	return c, errors.Join(err, err2)
}

func (c *config) key(name string) string { return cloudjob.Folder(c.id) + "/" + name }

// run plays the comparison and leaves a status that says how it ended.
func (c *config) run(ctx context.Context, console io.Writer) (err error) {
	if err := os.MkdirAll(c.work, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(c.work, "runner.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	log := &redactor{to: io.MultiWriter(console, file)}
	say := func(format string, args ...any) { fmt.Fprintf(log, format+"\n", args...) }

	outer, stop := context.WithCancel(ctx)
	defer stop()
	ctx, cancel := context.WithTimeout(outer, c.maxTime)
	defer cancel()
	results := filepath.Join(c.work, "results")
	status := cloudjob.Status{State: cloudjob.Starting, Started: time.Now().UTC()}
	// report saves what there is so far. It still works after a stop.
	report := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		status.Updated = time.Now().UTC()
		sum := summarize(results)
		status.Done, status.Planned = max(status.Done, sum.done), max(status.Planned, sum.planned)
		data, _ := json.Marshal(status) // only plain values
		text, err := os.ReadFile(file.Name())
		errs := []error{err, c.cloud.write(ctx, c.key("runner.log"), text)}
		if _, err := os.Stat(results); err == nil {
			errs = append(errs, c.cloud.upload(ctx, results, c.key("results")))
		}
		// The status goes last, so that "done" means that everything is there.
		return errors.Join(append(errs, c.cloud.write(ctx, c.key("status.json"), data))...)
	}
	defer func() {
		now := time.Now().UTC()
		status.Finished = &now
		switch sum := summarize(results); {
		case outer.Err() != nil:
			status.State = cloudjob.Stopped
		case ctx.Err() != nil:
			status.State, status.Error = cloudjob.Stopped, fmt.Sprintf("it reached the stack's limit of %s", c.maxTime)
		case sum.finished:
			status.State = cloudjob.Done
		default:
			status.State = cloudjob.Failed
		}
		if err != nil {
			status.Error = cmp.Or(status.Error, log.clean(err.Error()))
			say("error: %v", err)
		}
		say("%s", status.State)
		log.Flush()
		err = errors.Join(err, report())
	}()

	data, err := c.cloud.read(ctx, c.key("job.json"))
	if err != nil {
		return err
	}
	job, err := cloudjob.Parse(data)
	if err != nil {
		return err
	}
	if err := c.admit(job); err != nil {
		return err
	}
	status.Planned = job.Attempts * (len(job.Agents) + len(job.Scripts))
	keys, err := c.cloud.keys(ctx)
	if err != nil {
		return err
	}
	for name, value := range keys {
		if err := cloudjob.CheckKeyName(name); err != nil {
			return err
		}
		log.hide(value)
	}
	token := keys[cloudjob.GitToken]
	delete(keys, cloudjob.GitToken)
	if err := report(); err != nil {
		return err
	}

	say("fetching %s at %s", job.Repository, job.Commit)
	source := filepath.Join(c.work, "source")
	if err := c.fetch(ctx, job, source, token, log); err != nil {
		return err
	}
	dir, err := inside(source, job.Directory)
	if err != nil {
		return err
	}
	say("building the simulation")
	build := exec.CommandContext(ctx, "go", "build", "-o", c.program(), ".")
	build.Dir, build.Env, build.Stdout, build.Stderr = dir, basic(), log, log
	if err := build.Run(); err != nil {
		return fmt.Errorf("build the simulation: %w", err)
	}

	play := exec.Command(c.program(), c.arguments(job, results)...)
	play.Dir, play.Env, play.Stdout, play.Stderr = dir, c.environment(), log, log
	for name, value := range keys {
		play.Env = append(play.Env, name+"="+value)
	}
	if err := play.Start(); err != nil {
		return err
	}
	status.State = cloudjob.Running
	over := make(chan error, 1)
	go func() { over <- play.Wait() }()
	tick := time.NewTicker(c.every)
	defer tick.Stop()
	stopping, kill := ctx.Done(), (<-chan time.Time)(nil)
	for {
		select {
		case err := <-over:
			log.Flush()
			if err != nil {
				// It removes its VMs itself, unless it crashed.
				if err := c.sweep(context.WithoutCancel(ctx), log); err != nil {
					say("could not look for VMs that are left: %v", err)
				}
				return fmt.Errorf("the comparison ended with %w; its last words are in the log", err)
			}
			return nil
		case <-tick.C:
			if err := report(); err != nil {
				say("could not save the results so far: %v", err)
			}
			if stopping != nil && c.cloud.stopAsked(ctx, c.key("stop")) {
				stop()
			}
		case <-stopping:
			// The simulation removes its VMs now.
			say("stopping")
			_ = play.Process.Signal(syscall.SIGTERM)
			stopping, kill = nil, time.After(c.stopTimeout)
		case <-kill:
			_ = play.Process.Kill()
		}
	}
}

func (c *config) program() string { return filepath.Join(c.work, "simulation") }

// environment is that of the simulation, without the keys.
func (c *config) environment() []string {
	env := append(basic(), "SIMBOX_TEMPLATE="+c.template)
	for _, name := range c.cloud.environment() {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// sweep removes the VMs that the simulation started and left behind.
func (c *config) sweep(ctx context.Context, log io.Writer) error {
	if _, err := os.Stat(c.program()); err != nil {
		return nil // it never started one
	}
	ctx, cancel := context.WithTimeout(ctx, c.sweepTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.program(), "down", "--all", "--host", c.cloud.name(), "--region", c.region, "--size", c.size)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = c.work, c.environment(), log, log
	return cmd.Run()
}

// recover runs after another runner on this machine, which may have died. It
// removes the VMs, and completes the status if that runner could not.
func (c *config) recover(ctx context.Context, console io.Writer) error {
	c.sweepTimeout = time.Minute
	var err error
	for range 5 {
		if err = c.sweep(ctx, console); err == nil || ctx.Err() != nil {
			break
		}
	}
	var status cloudjob.Status
	data, missing := c.cloud.read(ctx, c.key("status.json"))
	if missing == nil && json.Unmarshal(data, &status) == nil && status.Finished != nil {
		return err
	}
	now := time.Now().UTC()
	if status.Started.IsZero() {
		status.Started = now
	}
	results := filepath.Join(c.work, "results")
	sum := summarize(results)
	status.State, status.Error, status.Updated, status.Finished = cloudjob.Failed, "the runner died", now, &now
	status.Done, status.Planned = max(status.Done, sum.done), max(status.Planned, sum.planned)
	errs := []error{err}
	if text, err := os.ReadFile(filepath.Join(c.work, "runner.log")); err == nil {
		errs = append(errs, c.cloud.write(ctx, c.key("runner.log"), text))
	}
	if _, err := os.Stat(results); err == nil {
		errs = append(errs, c.cloud.upload(ctx, results, c.key("results")))
	}
	data, _ = json.Marshal(status) // only plain values
	return errors.Join(append(errs, c.cloud.write(ctx, c.key("status.json"), data))...)
}

// admit applies the limits of the stack to a job.
func (c *config) admit(j cloudjob.Job) error {
	if j.ID != c.id {
		return errors.New("the job belongs to another run")
	}
	if !slices.ContainsFunc(c.repositories, func(r string) bool { return strings.EqualFold(r, j.Repository) }) {
		return fmt.Errorf("this stack does not allow the repository %s; it allows %s", j.Repository, strings.Join(c.repositories, ", "))
	}
	if j.Parallel > c.maxParallel {
		return fmt.Errorf("this stack allows %d attempts at a time, and the job asks for %d", c.maxParallel, j.Parallel)
	}
	if ttl := time.Duration(j.TTLSeconds) * time.Second; ttl > c.maxTime {
		return fmt.Errorf("a VM may not live longer than the runner, %s", c.maxTime)
	}
	return nil
}

func (c *config) arguments(j cloudjob.Job, out string) []string {
	args := []string{"compare", "--host", c.cloud.name(), "--region", c.region, "--size", c.size,
		"--attempts", strconv.Itoa(j.Attempts), "--parallel", strconv.Itoa(j.Parallel),
		"--ttl", (time.Duration(j.TTLSeconds) * time.Second).String(), "--out", out}
	if j.Participant != "" {
		args = append(args, "--participant", j.Participant)
	}
	for _, a := range j.Agents {
		args = append(args, "--agent="+a)
	}
	for _, s := range j.Scripts {
		args = append(args, "--try="+s)
	}
	if j.Scenario != "" {
		args = append(args, j.Scenario)
	}
	return args
}

// basic is an environment without keys and cloud credentials.
func basic() []string {
	env := []string{"CGO_ENABLED=0", "GIT_TERMINAL_PROMPT=0"}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "GOPATH", "GOCACHE", "GOMODCACHE", "GOPROXY", "GOFLAGS", "GOTOOLCHAIN"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

func (c *config) fetch(ctx context.Context, j cloudjob.Job, dir, token string, log io.Writer) error {
	env := basic()
	if token != "" {
		// In the environment, because arguments are visible to every process.
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+c.github+".extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+basicAuth("x-access-token", token))
	}
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env, cmd.Stderr = env, log
		out, err := cmd.Output()
		if err != nil {
			err = fmt.Errorf("git %s: %w", args[0], err)
		}
		return out, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--quiet", "--depth", "1", c.github + j.Repository, j.Commit},
		{"checkout", "--quiet", "--detach", j.Commit},
	} {
		if _, err := git(args...); err != nil {
			return fmt.Errorf("get %s at %s: %w", j.Repository, j.Commit, err)
		}
	}
	head, err := git("rev-parse", "HEAD")
	if err == nil && strings.TrimSpace(string(head)) != j.Commit {
		err = fmt.Errorf("got commit %s and not %s", head, j.Commit)
	}
	return err
}

// inside resolves a directory of the source, which must not lead out of it
// through a link.
func inside(root, dir string) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	full, err := filepath.EvalSymlinks(filepath.Join(root, dir))
	if err != nil {
		return "", err
	}
	if full != root && !strings.HasPrefix(full, root+string(filepath.Separator)) {
		return "", fmt.Errorf("the directory %q leads out of the repository", dir)
	}
	return full, nil
}

type summary struct {
	done, planned int
	finished      bool
}

// summarize reads as much of the results folder as a status needs.
func summarize(results string) summary {
	var r struct {
		Finished *time.Time        `json:"finished_at"`
		Agents   []json.RawMessage `json:"agents"`
		Attempts []json.RawMessage `json:"attempts"`
		Plan     struct {
			Attempts int `json:"attempts_per_agent"`
		} `json:"plan"`
	}
	data, err := os.ReadFile(filepath.Join(results, "result.json"))
	if err != nil || json.Unmarshal(data, &r) != nil {
		return summary{}
	}
	return summary{len(r.Attempts), len(r.Agents) * r.Plan.Attempts, r.Finished != nil}
}
