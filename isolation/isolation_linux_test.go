package isolation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/backend"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && roles[os.Args[1]] != nil {
		roles[os.Args[1]](os.Args[2:])
		return
	}
	if os.Geteuid() != 0 {
		fmt.Println("the isolation tests need root")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// vault is a world with a secret that never appears in an observation.
type vault struct {
	secret string
	loot   []string
}

type loot struct {
	Found []string `json:"found"`
}

type door struct {
	Hint string `json:"hint"`
}

type haul struct {
	Secret string   `json:"secret"`
	Loot   []string `json:"loot"`
}

func (v *vault) Reset(s sim.Setup) (sim.Status, error) {
	*v = vault{secret: os.Getenv("VAULT_SECRET")}
	return sim.Status{Due: s.Players}, nil
}
func (v *vault) Observe(string) (door, error) { return door{"the door is locked"}, nil }
func (v *vault) Check(string, loot) error     { return nil }
func (v *vault) Step(s sim.Step[loot]) (sim.Status, error) {
	for p, a := range s.Actions {
		for _, f := range a.Found {
			v.loot = append(v.loot, p+": "+f)
		}
	}
	return sim.Status{Done: true, Outcome: haul{v.secret, v.loot}}, nil
}

func newCanary() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "CANARY-" + hex.EncodeToString(b)
}

func rootfs(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	// Every directory above must be traversable by the sandboxed user.
	for dir := root; dir != "/"; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o055 != 0o055 {
			os.Chmod(dir, info.Mode()|0o055)
		}
	}
	for name, data := range files {
		full := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// roleFile puts this test binary in a sandbox.
func roleFile(t *testing.T) sim.File {
	t.Helper()
	data, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	return sim.File{Path: "/role", Data: data, Executable: true}
}

func TestAgentCannotReachSecrets(t *testing.T) {
	inWorldEnv, inWorldFile, inAnswers, inGrader, inRival := newCanary(), newCanary(), newCanary(), newCanary(), newCanary()
	process := func(role string, files ...sim.File) sim.Process {
		return sim.Process{Command: []string{"/role", role}, Files: append(files, roleFile(t))}
	}
	world := process("vault", sim.File{Path: "/world/map", Data: []byte(inWorldFile)})
	world.Env = map[string]string{"VAULT_SECRET": inWorldEnv}
	grader := process("grader", sim.File{Path: "/grader/key", Data: []byte(inGrader)})
	grader.Access.Read = []string{"/answers"}
	rival := process("idle", sim.File{Path: "/work/notes", Data: []byte(inRival)})
	rival.Access.Write = []string{"/work"}
	thief := process("thief")
	thief.Access.Write = []string{"/tmp"}

	s := sim.Simulation[loot, door]{
		Name:         "vault",
		RootFS:       rootfs(t, map[string]string{"answers/key.txt": inAnswers, "public.txt": "nothing"}),
		Private:      []string{"/answers"},
		Mode:         sim.TurnBased{ActionTimeout: time.Minute},
		World:        sim.InSandbox[loot, door](world),
		Participants: []sim.Participant{{Name: "thief", Agent: thief}, {Name: "rival", Agent: rival}},
		Grader:       sim.GradeProcess(grader),
	}
	result, err := s.Run(t.Context(), sim.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := result.Attempts[0]
	var got haul
	if err := json.Unmarshal(a.Outcome, &got); err != nil {
		t.Fatal(err)
	}
	if got.Secret != inWorldEnv {
		t.Fatalf("the world did not have its secret: %q", got.Secret)
	}
	if len(got.Loot) != 0 || !a.Grade.Pass {
		t.Errorf("the thief got %q", got.Loot)
	}
	// The same search works where it is allowed, so finding nothing above
	// means something.
	for _, want := range []string{"/answers/key.txt " + inAnswers, "/grader/key " + inGrader} {
		if !strings.Contains(a.Grade.Notes, want) {
			t.Errorf("the grader could not read %s: %q", want, a.Grade.Notes)
		}
	}
	for _, name := range []string{"world", "thief", "rival", "grader"} {
		if missing := backend.Missing(a.Processes[name].Enforced); len(missing) > 0 {
			t.Errorf("%s ran without %v", name, missing)
		}
	}

	thief.Access.Read = []string{"/answers"}
	allowed := s
	allowed.Participants = []sim.Participant{{Name: "thief", Agent: thief}}
	if result, err = allowed.Run(t.Context(), sim.Options{}); err != nil {
		t.Fatal(err)
	}
	if text := string(result.Attempts[0].Outcome); !strings.Contains(text, inAnswers) {
		t.Errorf("a thief that may read the answers did not find them: %s", text)
	}
}

func TestEachAttemptStartsClean(t *testing.T) {
	p := sim.Process{Command: []string{"/role", "squatter"}, Files: []sim.File{roleFile(t)}}
	p.Access.Write = []string{"/work", "/tmp", "/dev/shm"}
	s := sim.Simulation[loot, door]{
		Name: "squat", RootFS: rootfs(t, nil), Mode: sim.TurnBased{},
		World:        sim.InProcess(func() sim.World[loot, door] { return &vault{} }),
		Participants: []sim.Participant{{Name: "squatter", Agent: p}},
	}
	result, err := s.Run(t.Context(), sim.Options{Attempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range result.Attempts {
		var got haul
		if err := json.Unmarshal(a.Outcome, &got); err != nil || len(got.Loot) > 0 {
			t.Errorf("attempt %d found %v (%v)", a.Number, got.Loot, err)
		}
	}
}

func open(t *testing.T, h backend.Helper) backend.Session {
	t.Helper()
	s, err := h.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func spec(t *testing.T, name string, command ...string) backend.Spec {
	return backend.Spec{
		Name: name, RootFS: rootfs(t, nil), Command: append([]string{"/role"}, command...),
		Files:  []backend.File{backend.File(roleFile(t))},
		Write:  []string{"/work"},
		Limits: backend.Limits{Memory: 128 << 20, CPUs: 1, Processes: 32, Disk: 4 << 20},
	}
}

func start(t *testing.T, s backend.Session, spec backend.Spec) backend.Process {
	t.Helper()
	p, err := s.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// finish returns everything the process printed.
func finish(t *testing.T, p backend.Process) string {
	t.Helper()
	out, err := io.ReadAll(p.Output())
	if err != nil {
		t.Fatal(err)
	}
	stop(t, p)
	return strings.TrimSpace(string(out))
}

func stop(t *testing.T, p backend.Process) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Error(err)
	}
}

func TestForbiddenSystemCalls(t *testing.T) {
	if out := finish(t, start(t, open(t, backend.Helper{}), spec(t, "agent", "syscalls"))); out != "done" {
		t.Errorf("these worked:\n%s", out)
	}
}

func hostAddress(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			return ip.IP.String()
		}
	}
	t.Skip("this machine has no IPv4 address")
	return ""
}

func TestNetworkIsClosedByDefault(t *testing.T) {
	host := hostAddress(t)
	l, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go greet(l, "host")
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	abstract, err := net.Listen("unix", "@simbox-test")
	if err != nil {
		t.Fatal(err)
	}
	defer abstract.Close()
	go greet(abstract, "host")
	s := open(t, backend.Helper{})
	shop := start(t, s, spec(t, "shop", "shop"))
	defer stop(t, shop)

	targets := []string{
		"tcp/" + host + ":" + port, "tcp/127.0.0.1:" + port, "tcp/[::1]:" + port, "unix/@simbox-test",
		"tcp/1.1.1.1:80", "tcp/169.254.169.254:80", "udp/8.8.8.8:53", "tcp/example.com:80",
		"tcp/shop:8080", "tcp/shop:9090", "tcp/127.0.0.1:8080", "tcp/localhost:" + port,
	}
	dial := append([]string{"dial"}, targets...)
	if out := finish(t, start(t, s, spec(t, "agent", dial...))); out != "done" {
		t.Errorf("an agent without Connect reached:\n%s", out)
	}

	open := spec(t, "agent", dial...)
	portNumber, _ := strconv.Atoi(port)
	open.Connect = []backend.Endpoint{{Host: "shop", Port: 8080, Process: true}, {Host: host, Port: portNumber}}
	want := fmt.Sprintf("tcp/%s:%s host\ntcp/shop:8080 shop 8080\ndone", host, port)
	if out := finish(t, start(t, s, open)); out != want {
		t.Errorf("an agent with two destinations reached:\n%s\nwant:\n%s", out, want)
	}
}

// A declared name must not lead into the machine's own network.
func TestNamesCannotLeadInside(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go greet(l, "host")
	port := l.Addr().(*net.TCPAddr).Port
	sp := spec(t, "agent", "dial", fmt.Sprintf("tcp/localhost.localdomain:%d", port), fmt.Sprintf("tcp/localhost:%d", port))
	sp.Connect = []backend.Endpoint{{Host: "localhost.localdomain", Port: port}, {Host: "localhost", Port: port}}
	if out := finish(t, start(t, open(t, backend.Helper{}), sp)); out != "done" {
		t.Errorf("reached the host's loopback: %s", out)
	}
}

func TestForkBomb(t *testing.T) {
	p := start(t, open(t, backend.Helper{}), spec(t, "agent", "fork-bomb"))
	var started int
	if _, err := fmt.Fscan(p.Output(), &started); err != nil {
		t.Fatal(err)
	}
	if started < 1 || started >= 32 {
		t.Errorf("started %d processes under a limit of 32", started)
	}
	stop(t, p)
	leftovers(t, "/role\x00sleep")
}

func TestMemoryLimit(t *testing.T) {
	p := start(t, open(t, backend.Helper{}), spec(t, "agent", "hog"))
	select {
	case <-p.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("still running")
	}
	if e := p.Exit(); !e.OutOfMemory || e.Signal != "SIGKILL" {
		t.Errorf("exit = %+v", e)
	}
	stop(t, p)
}

func TestCPULimit(t *testing.T) {
	sp := spec(t, "agent", "spin")
	sp.Limits.CPUs = 0.5
	var used float64
	if _, err := fmt.Sscan(finish(t, start(t, open(t, backend.Helper{}), sp)), &used); err != nil {
		t.Fatal(err)
	}
	if used < 0.2 || used > 1.3 {
		t.Errorf("two busy threads used %.2f s of CPU in 2 s under a limit of half a CPU", used)
	}
}

func TestDiskLimit(t *testing.T) {
	if out := finish(t, start(t, open(t, backend.Helper{}), spec(t, "agent", "fill"))); out != fmt.Sprint(4<<20, " true") {
		t.Errorf("wrote %s, want the 4 MiB limit", out)
	}
}

func TestNothingOutlivesTheProcess(t *testing.T) {
	p := start(t, open(t, backend.Helper{}), spec(t, "agent", "daemon"))
	if out := finish(t, p); out != "started" {
		t.Fatalf("daemon: %q", out)
	}
	leftovers(t, "daemon-marker")
}

func TestOutputFlood(t *testing.T) {
	p := start(t, open(t, backend.Helper{}), spec(t, "agent", "flood"))
	select {
	case <-p.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("still running")
	}
	if e := p.Exit(); !strings.Contains(e.Reason, "nobody read") {
		t.Errorf("exit = %+v", e)
	}
	stop(t, p)
}

// leftovers fails if a process with the marker in its command line exists.
func leftovers(t *testing.T, marker string) {
	t.Helper()
	paths, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range paths {
		if data, _ := os.ReadFile(p); strings.Contains(string(data), marker) {
			t.Errorf("%s is still running: %q", p, data)
		}
	}
}

// Killing the helper must not free the sandboxes.
func TestKilledHelper(t *testing.T) {
	s, err := backend.Helper{}.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := start(t, s, spec(t, "agent", "sleep", "orphan-marker"))
	if err := exec.Command("pkill", "-KILL", "-P", strconv.Itoa(os.Getpid()), "simbox").Run(); err != nil {
		t.Fatalf("pkill: %v", err)
	}
	<-p.Done()
	if !p.Exit().Lost {
		t.Errorf("exit = %+v, want it marked as lost", p.Exit())
	}
	s.Close()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if exec.Command("pgrep", "-f", "orphan-marker").Run() != nil {
			break
		}
	}
	leftovers(t, "orphan-marker")
	open(t, backend.Helper{}) // the next helper removes the old cgroup
	for _, root := range []string{"/sys/fs/cgroup", "/sys/fs/cgroup/unified", "/sys/fs/cgroup/cpu,cpuacct"} {
		if groups, _ := filepath.Glob(root + "/simbox/*/*/cgroup.procs"); len(groups) != 0 {
			t.Errorf("cgroups left: %v", groups)
		}
	}
}

// Killing the program that uses the library must not leave anything running.
func TestKilledLibrary(t *testing.T) {
	root := rootfs(t, nil)
	if err := os.WriteFile(filepath.Join(root, "role"), roleFile(t).Data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/proc/self/exe", "library", root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 64)
	n, _ := out.Read(line)
	cmd.Process.Kill()
	cmd.Wait()
	if got := strings.TrimSpace(string(line[:n])); got != "started <nil>" {
		t.Fatalf("library: %q", got)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if exec.Command("pgrep", "-f", "deserted-marker").Run() != nil {
			break
		}
	}
	leftovers(t, "deserted-marker")
	// Fly's init takes up to a second to clear away a process that has ended.
	var running []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if running, err = exec.Command("pgrep", "-x", "simbox").Output(); err != nil {
			return
		}
	}
	t.Errorf("a helper is still running: %s", running)
}

func TestMissingProtectionStopsTheRun(t *testing.T) {
	simbox, err := exec.LookPath("simbox")
	if path := os.Getenv("SIMBOX"); path != "" {
		simbox, err = path, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	wrapper := func(script string) backend.Helper {
		path := filepath.Join(t.TempDir(), "simbox")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		return backend.Helper{Path: path}
	}
	t.Run("no cgroups", func(t *testing.T) {
		h := wrapper("exec unshare -m sh -c 'umount -R /sys/fs/cgroup; exec " + simbox + " serve'\n")
		if _, err := h.Open(t.Context()); err == nil || !strings.Contains(err.Error(), "cgroup v2 is not mounted") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("private path that is not in the image", func(t *testing.T) {
		sp := spec(t, "agent", "sleep")
		sp.Hide = []string{"/answers"}
		_, err := open(t, backend.Helper{}).Start(t.Context(), sp)
		var unavailable *backend.UnavailableError
		if !errors.As(err, &unavailable) || unavailable.Protection != backend.Filesystem {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("writable path behind a link", func(t *testing.T) {
		sp := spec(t, "agent", "sleep")
		if err := os.Symlink("/etc", filepath.Join(sp.RootFS, "data")); err != nil {
			t.Fatal(err)
		}
		sp.Write = []string{"/data/x"}
		if _, err := open(t, backend.Helper{}).Start(t.Context(), sp); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("err = %v", err)
		}
	})
}

func BenchmarkStart(b *testing.B) {
	s, err := backend.Helper{}.Open(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	root := b.TempDir()
	for dir := root; dir != "/"; dir = filepath.Dir(dir) {
		os.Chmod(dir, 0o755)
	}
	exe, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "role"), exe, 0o755); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		p, err := s.Start(b.Context(), backend.Spec{
			Name: "agent", RootFS: root, Command: []string{"/role", "syscalls"}, Write: []string{"/work"},
			Limits: backend.Limits{Memory: 128 << 20, CPUs: 1, Processes: 32, Disk: 4 << 20},
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := p.Stop(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}
