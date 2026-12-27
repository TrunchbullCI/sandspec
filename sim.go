// Package sim declares and runs simulations that AI models act in.
//
// A [Simulation] is a plain value: a world, the participants who act in it,
// what each part may touch, and how it is graded. [TurnBased] worlds wait for
// the participants who are due. [Dynamic] worlds tick whether or not anyone
// has acted. Every [Process] runs in its own sandbox; Go functions run in the
// calling program and are trusted.
package sim

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/TrunchbullCI/sandspec/backend"
)

// Simulation declares everything about a simulation. A is the type of an
// action, O the type of an observation; both travel as JSON.
type Simulation[A, O any] struct {
	Name    string
	Version string

	// Image is the OCI image every process runs in. Pin it by digest to make
	// runs repeatable. RootFS is a directory on the Linux machine, used
	// instead of an image.
	Image  string
	RootFS string
	// Private lists image paths that no process can see unless its
	// Access.Read names them.
	Private []string

	Mode         Mode
	World        WorldSource[A, O]
	Services     []Process
	Participants []Participant
	Grader       Grader
	// Limits are the defaults for every process.
	Limits Limits
}

// Participant is a seat in the simulation and the agent that fills it.
type Participant struct {
	Name string
	// Instructions are passed to the agent when it joins.
	Instructions string
	Agent        Agent
	// User is who the agent is in the sandbox of a [Scenario].
	User string
}

// Process is a command that runs in its own sandbox. It can be a
// participant's [Agent], a world, a service or a grader.
type Process struct {
	// Name is required for services and ignored elsewhere.
	Name    string
	Command []string
	Env     map[string]string
	// Dir is the working directory. It defaults to the image's.
	Dir string
	// Image overrides Simulation.Image.
	Image string
	// Files exist only in this process's sandbox.
	Files  []File
	Access Access
	Limits Limits
}

// Access says what a process may touch beyond its read-only image.
type Access struct {
	// Read lists the Simulation.Private paths this process may see.
	Read []string
	// Write lists directories the process may write to. Each starts empty in
	// every attempt, apart from Files placed in it.
	Write []string
	// Connect lists reachable TCP destinations as "host:port". A host that
	// is the name of a service, or "world", means that process. Nothing else
	// is reachable.
	Connect []string
}

// Limits caps a process. Zero fields use Simulation.Limits, then
// [DefaultLimits].
type Limits struct {
	Memory    int64   // bytes; swap is always off
	CPUs      float64 // 0.5 is half a core
	Processes int     // processes and threads together
	Disk      int64   // bytes for each Write path; also counts against Memory
}

// DefaultLimits apply where a declaration sets none.
var DefaultLimits = Limits{Memory: 256 << 20, CPUs: 1, Processes: 64, Disk: 64 << 20}

func (l Limits) or(d Limits) Limits {
	if l.Memory == 0 {
		l.Memory = d.Memory
	}
	if l.CPUs == 0 {
		l.CPUs = d.CPUs
	}
	if l.Processes == 0 {
		l.Processes = d.Processes
	}
	if l.Disk == 0 {
		l.Disk = d.Disk
	}
	return l
}

// File is a file placed in one process's sandbox.
type File struct {
	Path       string
	Data       []byte
	Executable bool
}

// Dir returns every regular file in fsys as a File under prefix. It panics if
// fsys cannot be read, so use it with embedded files.
func Dir(prefix string, fsys fs.FS) []File {
	var files []File
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := fs.ReadFile(fsys, name)
		files = append(files, File{Path: path.Join(prefix, name), Data: data})
		return err
	})
	if err != nil {
		panic(fmt.Sprintf("sim.Dir(%q): %v", prefix, err))
	}
	return files
}

const worldName, graderName = "world", "grader"

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func checkName(kind, name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("%s name %q must be 1 to 32 lowercase letters, digits or dashes", kind, name)
	}
	return nil
}

func (s Simulation[A, O]) validate() error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	add(checkName("simulation", s.Name))
	if s.World == nil {
		add(errors.New("World is required"))
	}
	if s.Mode == nil {
		add(errors.New("Mode is required: TurnBased{...} or Dynamic{...}"))
	} else {
		add(s.Mode.validate())
	}
	if len(s.Participants) == 0 {
		add(errors.New("at least one participant is required"))
	}
	if s.Image != "" && s.RootFS != "" {
		add(errors.New("set Image or RootFS, not both"))
	}
	for _, p := range s.Private {
		add(checkPath("Private", p))
	}
	seen := map[string]bool{worldName: true, graderName: true}
	unique := func(kind, name string) {
		add(checkName(kind, name))
		if seen[name] {
			add(fmt.Errorf("the name %q is used twice or reserved", name))
		}
		seen[name] = true
	}
	for _, p := range s.Services {
		unique("service", p.Name)
	}
	for _, p := range s.Participants {
		unique("participant", p.Name)
		if p.Agent == nil {
			add(fmt.Errorf("participant %q has no Agent", p.Name))
		}
	}
	return errors.Join(errs...)
}

func checkPath(field, p string) error {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
		return fmt.Errorf("%s path %q must be absolute, clean and not the root", field, p)
	}
	for _, reserved := range []string{"/proc", "/dev", "/sys"} {
		if (p == reserved || strings.HasPrefix(p, reserved+"/")) && p != "/dev/shm" {
			return fmt.Errorf("%s path %q is managed by the sandbox", field, p)
		}
	}
	return nil
}

// boxDefaults are the parts of a declaration every process inherits.
type boxDefaults struct {
	image, rootfs string
	private       []string
	limits        Limits
	peers         []string
}

func (s Simulation[A, O]) boxDefaults() boxDefaults {
	d := boxDefaults{
		image: s.Image, rootfs: s.RootFS, private: s.Private,
		limits: s.Limits.or(DefaultLimits),
	}
	if _, ok := s.World.(inSandbox[A, O]); ok {
		d.peers = append(d.peers, worldName)
	}
	for _, p := range s.Services {
		d.peers = append(d.peers, p.Name)
	}
	return d
}

func (p Process) spec(name string, d boxDefaults) (backend.Spec, error) {
	fail := func(err error) (backend.Spec, error) {
		return backend.Spec{}, fmt.Errorf("process %q: %w", name, err)
	}
	if len(p.Command) == 0 {
		return fail(errors.New("Command is required"))
	}
	limits := p.Limits.or(d.limits)
	if limits.Memory < 0 || limits.CPUs < 0 || limits.Processes < 0 || limits.Disk < 0 {
		return fail(errors.New("limits must not be negative"))
	}
	spec := backend.Spec{
		Name: name, Command: p.Command, Env: p.Env, Dir: p.Dir,
		Image: d.image, RootFS: d.rootfs, Write: p.Access.Write,
		Limits: backend.Limits(limits),
	}
	if p.Image != "" {
		spec.Image, spec.RootFS = p.Image, ""
	}
	if spec.Image == "" && spec.RootFS == "" {
		return fail(errors.New("no Image or RootFS to run in"))
	}
	for _, w := range p.Access.Write {
		if err := checkPath("Write", w); err != nil {
			return fail(err)
		}
	}
	for _, r := range p.Access.Read {
		if !slices.Contains(d.private, r) {
			return fail(fmt.Errorf("Read path %q is not in Simulation.Private; other image paths are readable already", r))
		}
	}
	for _, h := range d.private {
		if !slices.Contains(p.Access.Read, h) {
			spec.Hide = append(spec.Hide, h)
		}
	}
	for _, f := range p.Files {
		if err := checkPath("File", f.Path); err != nil {
			return fail(err)
		}
		spec.Files = append(spec.Files, backend.File(f))
	}
	for _, c := range p.Access.Connect {
		host, portText, err := net.SplitHostPort(c)
		if err != nil {
			return fail(fmt.Errorf("Connect %q must be host:port", c))
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 || host == "" {
			return fail(fmt.Errorf("Connect %q must be host:port", c))
		}
		spec.Connect = append(spec.Connect, backend.Endpoint{
			Host: host, Port: port, Process: slices.Contains(d.peers, host),
		})
	}
	return spec, nil
}
