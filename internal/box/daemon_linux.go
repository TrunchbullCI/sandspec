package box

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
	"github.com/TrunchbullCI/sandspec/internal/proxy"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	socketPath = "/run/simbox/daemon.sock"
	daemonLog  = "/var/log/simbox.log"
	// idleLife is how long a helper without a sandbox stays.
	idleLife = time.Hour
	maxFeed  = 64 << 20
)

// feed keeps JSON lines in memory for anyone who follows them.
type feed struct {
	mu      sync.Mutex
	cond    sync.Cond
	lines   [][]byte
	size    int
	dropped int
	round   int // increases when the feed starts over
}

func newFeed() *feed {
	f := &feed{}
	f.cond.L = &f.mu
	return f
}

func (f *feed) add(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Once something is missing, what follows would mislead.
	if f.dropped > 0 || f.size+len(data) > maxFeed {
		f.dropped++
		return
	}
	f.lines = append(f.lines, append(data, '\n'))
	f.size += len(data) + 1
	f.cond.Broadcast()
}

func (f *feed) cut() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dropped > 0
}

func (f *feed) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines, f.size, f.dropped = nil, 0, 0
	f.round++
	f.cond.Broadcast()
}

func (f *feed) serve(w http.ResponseWriter, r *http.Request) {
	follow := r.URL.Query().Get("follow") != ""
	stop := context.AfterFunc(r.Context(), func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.cond.Broadcast()
	})
	defer stop()
	flusher, _ := w.(http.Flusher)
	at, round := 0, -1
	for {
		f.mu.Lock()
		if round != f.round {
			at, round = 0, f.round
		}
		for at == len(f.lines) && round == f.round && follow && r.Context().Err() == nil {
			f.cond.Wait()
		}
		if round != f.round {
			f.mu.Unlock()
			continue
		}
		lines := f.lines[at:]
		at = len(f.lines)
		f.mu.Unlock()
		for _, l := range lines {
			if _, err := w.Write(l); err != nil {
				return
			}
		}
		flusher.Flush()
		if !follow || r.Context().Err() != nil {
			return
		}
	}
}

// daemon owns the one sandbox of a VM. It outlives the connections to it and
// ends itself when its time is up.
type daemon struct {
	version string
	group   *group
	forker  *forker

	runs        *feed
	connections *feed

	mu      sync.Mutex
	system  *system
	layers  *built
	boots   int
	expires time.Time
	timer   *time.Timer
	quit    context.CancelFunc
	leaving atomic.Bool // it was told to stop, so nobody new should come
	done    context.Context
}

func helperVersion() (string, error) {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// Daemon serves until it is told to stop or its time is up.
func Daemon() error {
	if os.Geteuid() != 0 {
		return errors.New("the helper must run as root")
	}
	lock, err := holdLock()
	if err != nil {
		return err
	}
	defer lock.Close()
	version, err := helperVersion()
	if err != nil {
		return err
	}
	if _, err := findCgroups(); err != nil {
		if _, err := Prepare(); err != nil {
			return fmt.Errorf("control groups: %w", err)
		}
	}
	group, err := newGroup()
	if err != nil {
		return err
	}
	defer group.remove()
	removeOldDisks()
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(socketPath)
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer cancel()
	d := &daemon{version: version, group: group, forker: newForker(), runs: newFeed(), connections: newFeed(), quit: cancel, done: ctx}
	d.expire(idleLife)
	server := &http.Server{Handler: d.routes(), Protocols: &http.Protocols{}}
	server.Protocols.SetUnencryptedHTTP2(true)
	context.AfterFunc(ctx, func() { server.Close() })
	err = server.Serve(l)
	<-ctx.Done()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.system != nil {
		if stopErr := d.system.stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// removeOldDisks clears what a killed helper left.
func removeOldDisks() {
	live := filepath.Join(stateDir, "live")
	entries, _ := os.ReadDir(live)
	for _, e := range entries {
		if e.IsDir() {
			_ = removeDisk(filepath.Join(live, e.Name()))
		}
	}
}

func (d *daemon) expire(after time.Duration) {
	d.expires = time.Now().Add(after)
	if d.timer != nil {
		d.timer.Stop()
	}
	d.timer = time.AfterFunc(after, d.quit)
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", d.info)
	mux.HandleFunc("POST /up", d.up)
	mux.HandleFunc("POST /reset", d.reset)
	mux.HandleFunc("POST /exec", d.exec)
	mux.HandleFunc("POST /network", d.network)
	mux.HandleFunc("POST /proxy", d.proxyRules)
	mux.HandleFunc("POST /freeze", d.freeze)
	mux.HandleFunc("POST /dial", d.dial)
	mux.HandleFunc("POST /ask", d.ask)
	mux.HandleFunc("GET /runs", d.runs.serve)
	mux.HandleFunc("GET /connections", d.connections.serve)
	mux.HandleFunc("POST /quit", func(w http.ResponseWriter, _ *http.Request) {
		d.leaving.Store(true)
		w.WriteHeader(http.StatusNoContent)
		time.AfterFunc(50*time.Millisecond, d.quit)
	})
	return mux
}

func (d *daemon) info(w http.ResponseWriter, _ *http.Request) {
	if d.leaving.Load() {
		http.Error(w, "the helper is stopping", http.StatusServiceUnavailable)
		return
	}
	var uts unix.Utsname
	_ = unix.Uname(&uts)
	d.mu.Lock()
	defer d.mu.Unlock()
	i := wire.Info{Version: d.version, Arch: runtime.GOARCH, Kernel: unix.ByteSliceToString(uts.Release[:]), Expires: d.expires}
	if d.system != nil && d.system.running() {
		i.Sandbox = d.system.plan.Name
		i.Requests = map[string]int{}
		for _, p := range d.system.proxies {
			i.Requests[p.Name] = p.Used()
		}
		i.RunsCut, i.ConnectionsCut = d.runs.cut(), d.connections.cut()
	}
	_ = json.NewEncoder(w).Encode(i)
}

// stream answers with one JSON value per line, each sent at once.
type stream struct {
	mu  sync.Mutex
	w   http.ResponseWriter
	enc *json.Encoder
}

func newStream(w http.ResponseWriter) *stream { return &stream{w: w, enc: json.NewEncoder(w)} }

func (s *stream) send(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(v)
	s.w.(http.Flusher).Flush()
}

func (d *daemon) up(w http.ResponseWriter, r *http.Request) {
	out := newStream(w)
	var req wire.UpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		out.send(wire.Progress{Error: err.Error()})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.TTL <= 0 {
		req.TTL = idleLife
	}
	d.expire(req.TTL)
	ready, err := d.start(r.Context(), &req.Plan, func(text string) { out.send(wire.Progress{Text: text}) })
	if err != nil {
		out.send(wire.Progress{Error: err.Error()})
		return
	}
	out.send(wire.Progress{Ready: ready})
}

func (d *daemon) start(ctx context.Context, p *wire.Plan, progress func(string)) (*wire.Ready, error) {
	if err := d.down(); err != nil {
		return nil, err
	}
	began := time.Now()
	layers, err := d.build(ctx, p, progress)
	if err != nil {
		return nil, err
	}
	d.layers = layers
	ready := &wire.Ready{
		Base: layers.base, Arch: runtime.GOARCH, Records: layers.records, Built: layers.fresh, Build: time.Since(began),
	}
	progress("starting " + p.Name)
	return ready, d.bootAndCheck(ctx, p, ready)
}

func (d *daemon) down() error {
	if d.system == nil {
		return nil
	}
	err := d.system.stop()
	d.system = nil
	return err
}

func (d *daemon) bootAndCheck(ctx context.Context, p *wire.Plan, ready *wire.Ready) error {
	d.runs.reset()
	d.connections.reset()
	began := time.Now()
	s, err := d.boot(ctx, p, d.layers.dirs)
	if err != nil {
		return err
	}
	ready.Boot, began = time.Since(began), time.Now()
	var f findings
	if err := s.call("check", p.Checks, &f); err != nil {
		return errors.Join(err, s.stop())
	}
	if len(f.Problems) > 0 {
		return errors.Join(fmt.Errorf("the sandbox does not match its declaration:\n- %s", strings.Join(f.Problems, "\n- ")), s.stop())
	}
	ready.Verify, ready.Warnings = time.Since(began), f.Warnings
	enforced, err := s.verify()
	if err != nil {
		return errors.Join(err, s.stop())
	}
	ready.Enforced, _ = json.Marshal(enforced)
	ready.Tokens = nil
	for _, vars := range s.access {
		for name, v := range vars {
			if strings.HasSuffix(name, "_TOKEN") {
				ready.Tokens = append(ready.Tokens, v)
			}
		}
	}
	d.system = s
	return nil
}

// verify reads back what limits the whole sandbox.
func (s *system) verify() ([]backend.Protection, error) {
	proc := fmt.Sprintf("/proc/%d", s.cmd.Process.Pid)
	var got []backend.Protection
	for _, n := range []struct{ name, kind, detail string }{
		{backend.Filesystem, "mnt", "its own root filesystem; the helper, keys and grader are not in it"},
		{backend.Processes, "pid", "own PID namespace"}, {backend.IPC, "ipc", "own IPC namespace"}, {backend.Hostname, "uts", "own UTS namespace"},
		{backend.Network, "net", "one link, to a user-space gateway that refuses what is not declared"},
	} {
		if err := separate(proc, n.kind); err != nil {
			return nil, protectionError(n.name, err)
		}
		got = append(got, backend.Protection{Name: n.name, Detail: n.detail})
	}
	// The checks of a single process apply to the whole sandbox as well.
	b := &box{cgroup: s.cgroup, spec: backend.Spec{Limits: backend.Limits(s.plan.Limits)}}
	limit, err := os.ReadFile(s.cgroup.file("memory.max"))
	if err != nil {
		return nil, protectionError(backend.Memory, err)
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64); err != nil || n > s.plan.Limits.Memory {
		return nil, protectionError(backend.Memory, fmt.Errorf("memory.max is %q", limit))
	}
	if err := s.cgroup.expect("pids.max", strconv.Itoa(s.plan.Limits.Processes)); err != nil {
		return nil, protectionError(backend.ProcessLimit, err)
	}
	cpu := fmt.Sprintf("%g CPUs", b.spec.Limits.CPUs)
	if s.cgroup.fs.cpuV1 == "" {
		err = s.cgroup.expect("cpu.max", fmt.Sprintf("%d %d", cpuQuota(b.spec.Limits.CPUs), cpuPeriod))
	} else {
		var quota []byte
		quota, err = os.ReadFile(filepath.Join(s.cgroup.fs.cpuV1, s.cgroup.path, "cpu.cfs_quota_us"))
		if err == nil {
			err = expect("cpu.cfs_quota_us", strings.TrimSpace(string(quota)), strconv.FormatInt(cpuQuota(b.spec.Limits.CPUs), 10))
		}
		cpu += " (cgroup v1)"
	}
	if err != nil {
		return nil, protectionError(backend.CPU, err)
	}
	var disk unix.Statfs_t
	if err := unix.Statfs(s.disk, &disk); err != nil || int64(disk.Blocks)*disk.Bsize > s.plan.Limits.Disk {
		return nil, protectionError(backend.Disk, fmt.Errorf("the disk is larger than its limit: %v", err))
	}
	return append(got,
		backend.Protection{Name: backend.Memory, Detail: size(s.plan.Limits.Memory)},
		backend.Protection{Name: backend.ProcessLimit, Detail: strconv.Itoa(s.plan.Limits.Processes) + " processes and threads"},
		backend.Protection{Name: backend.CPU, Detail: cpu},
		backend.Protection{Name: backend.Disk, Detail: size(s.plan.Limits.Disk)},
	), nil
}

func (d *daemon) reset(w http.ResponseWriter, r *http.Request) {
	out := newStream(w)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.system == nil {
		out.send(wire.Progress{Error: errNotRunning.Error()})
		return
	}
	p := d.system.plan
	if err := d.down(); err != nil {
		out.send(wire.Progress{Error: err.Error()})
		return
	}
	ready := &wire.Ready{Base: d.layers.base, Arch: runtime.GOARCH, Records: d.layers.records}
	if err := d.bootAndCheck(r.Context(), p, ready); err != nil {
		out.send(wire.Progress{Error: err.Error()})
		return
	}
	out.send(wire.Progress{Ready: ready})
}

var errNotRunning = errors.New("no sandbox is running here")

func (d *daemon) current() (*system, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.system == nil {
		return nil, errNotRunning
	}
	return d.system, nil
}

// runLine is one line of the log of what agents ran.
type runLine struct {
	Time  time.Time     `json:"time"`
	Run   int           `json:"run"`
	User  string        `json:"user,omitempty"`
	Start []string      `json:"start,omitempty"`
	Out   string        `json:"out,omitempty"`
	Err   string        `json:"err,omitempty"`
	Exit  *backend.Exit `json:"exit,omitempty"`
}

// admit checks who a command runs as, and makes its token work until revoke.
func (s *system) admit(x wire.Exec) (revoke func(), err error) {
	revoke = func() {}
	if x.User != "" && x.User != "root" && !slices.Contains(s.plan.Agents, x.User) {
		return revoke, fmt.Errorf("%q is not a User with Agent set", x.User)
	}
	if x.Token == "" {
		return revoke, nil
	}
	p, err := s.proxy(x.Proxy)
	if err != nil {
		return revoke, err
	}
	p.Grant(x.Token, x.User)
	return func() { p.Revoke(x.Token) }, nil
}

// exec runs one command. The first line of the request describes it and the
// rest is its input. The command ends when the request does.
func (d *daemon) exec(w http.ResponseWriter, r *http.Request) {
	out := newStream(w)
	fail := func(err error) { out.send(wire.Chunk{Error: err.Error()}) }
	var x wire.Exec
	if err := json.NewDecoder(oneLine{r.Body}).Decode(&x); err != nil {
		fail(err)
		return
	}
	if len(x.Args) == 0 {
		fail(errors.New("there is no command"))
		return
	}
	d.mu.Lock()
	s := d.system
	var c *command
	err := errNotRunning
	run := 0
	revoke := func() {}
	if s != nil {
		if revoke, err = s.admit(x); err == nil {
			c, err = s.enter(entry{Exec: x, Env: s.env(cmp.Or(x.User, "root"))})
			run = s.runs
		}
	}
	d.mu.Unlock()
	defer revoke()
	if err != nil {
		fail(err)
		return
	}
	defer c.stop()
	log := func(runLine) {}
	if x.Kind != "" {
		log = func(l runLine) {
			l.Time, l.Run = time.Now(), run
			d.runs.add(l)
		}
	}
	log(runLine{User: x.User, Start: x.Args})
	enforced, _ := json.Marshal(c.enforced)
	out.send(wire.Chunk{Enforced: enforced})
	stop := context.AfterFunc(r.Context(), func() { _ = c.cgroup.kill() })
	defer stop()
	go func() {
		io.Copy(c.stdin, r.Body)
		c.stdin.Close()
	}()
	var wg sync.WaitGroup
	relay := func(f *os.File, send func([]byte)) {
		buf := make([]byte, 32<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				send(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}
	wg.Go(func() {
		relay(c.stdout, func(b []byte) { out.send(wire.Chunk{Out: b}); log(runLine{Out: string(b)}) })
	})
	wg.Go(func() {
		relay(c.stderr, func(b []byte) { out.send(wire.Chunk{Err: b}); log(runLine{Err: string(b)}) })
	})
	// What the command leaves running would hold its output open, so it ends
	// with the command.
	exit := c.wait()
	revoke()
	_ = c.cgroup.kill()
	wg.Wait()
	if err := c.stop(); err != nil {
		fail(err)
		return
	}
	log(runLine{Exit: &exit})
	data, _ := json.Marshal(exit)
	out.send(wire.Chunk{Exit: data})
}

func (d *daemon) network(w http.ResponseWriter, r *http.Request) {
	var n wire.Network
	err := json.NewDecoder(r.Body).Decode(&n)
	s, runErr := d.current()
	if err = errors.Join(err, runErr); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.gateway.setRules(n)
	w.WriteHeader(http.StatusNoContent)
}

func (d *daemon) proxyRules(w http.ResponseWriter, r *http.Request) {
	var n wire.ProxyRules
	err := json.NewDecoder(r.Body).Decode(&n)
	s, runErr := d.current()
	if err = errors.Join(err, runErr); err == nil {
		var x *proxy.Proxy
		if x, err = s.proxy(n.Name); err == nil {
			x.SetRules(n.Rules)
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *daemon) freeze(w http.ResponseWriter, r *http.Request) {
	s, err := d.current()
	if err == nil {
		err = s.cgroup.freeze(r.URL.Query().Get("frozen") == "true")
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// dial joins the request to a TCP connection into the sandbox.
func (d *daemon) dial(w http.ResponseWriter, r *http.Request) {
	port, _ := strconv.Atoi(r.URL.Query().Get("port"))
	s, err := d.current()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	conn, err := s.gateway.connect(r.Context(), port)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer conn.Close()
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	flusher.Flush()
	go func() {
		io.Copy(conn, r.Body)
		if c, ok := conn.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
	}()
	stop := context.AfterFunc(r.Context(), func() { conn.Close() })
	defer stop()
	buf := make([]byte, 32<<10)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

// Connect joins standard input and output to the daemon, starting it if
// needed. A daemon from another build of the helper is replaced.
func Connect() error {
	if os.Geteuid() != 0 {
		return errors.New("the helper must run as root")
	}
	version, err := helperVersion()
	if err != nil {
		return err
	}
	running, err := daemonInfo()
	if err == nil && running.Version != version {
		if err := stopDaemon(); err != nil {
			return err
		}
		running, err = wire.Info{}, errors.New("replaced")
	}
	// One that is stopping holds the lock until it has cleaned up.
	for deadline := time.Now().Add(20 * time.Second); err != nil && daemonAlive() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		running, err = daemonInfo()
	}
	if err != nil || running.Version != version {
		if err := startDaemon(); err != nil {
			return err
		}
	}
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return err
	}
	go func() {
		io.Copy(conn, os.Stdin)
		conn.Close()
	}()
	_, err = io.Copy(os.Stdout, conn)
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

func daemonClient() *http.Client {
	t := &http.Transport{
		Protocols:   &http.Protocols{},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", socketPath) },
	}
	t.Protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: t, Timeout: 5 * time.Second}
}

func daemonInfo() (wire.Info, error) {
	var i wire.Info
	r, err := daemonClient().Get("http://simbox/info")
	if err != nil {
		return i, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return i, fmt.Errorf("the helper answered %s", r.Status)
	}
	return i, json.NewDecoder(r.Body).Decode(&i)
}

func stopDaemon() error {
	r, err := daemonClient().Post("http://simbox/quit", "", nil)
	if err != nil {
		return err
	}
	r.Body.Close()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !daemonAlive() {
			return nil
		}
	}
	return errors.New("the old helper did not stop")
}

// Quit stops the daemon and its sandbox, if one is running.
func Quit() error {
	if !daemonAlive() {
		return nil
	}
	return stopDaemon()
}

// Status prints what is running, or nothing.
func Status() error {
	if !daemonAlive() {
		return nil
	}
	i, err := daemonInfo()
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(i)
}

const lockPath = "/run/simbox/daemon.lock"

// daemonAlive reports whether a daemon holds the lock, which it does until it
// has cleaned up.
func daemonAlive() bool {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
}

func startDaemon() error {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	log, err := os.OpenFile(daemonLog, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	self, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "daemon")
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := daemonInfo(); err == nil {
			return nil
		}
		select {
		case <-exited:
			if _, err := daemonInfo(); err == nil {
				return nil // another connection started one first
			}
			text, _ := os.ReadFile(daemonLog)
			return fmt.Errorf("the helper did not start: %s", strings.TrimSpace(string(text)))
		default:
		}
	}
	return errors.New("the helper did not answer")
}

// holdLock keeps a second daemon from starting.
func holdLock() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another helper is running")
	}
	return f, nil
}
