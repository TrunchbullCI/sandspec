package sandbox

import (
	"io/fs"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
)

// Item is one part of a declaration. The functions and structs of this package
// make them; a function of yours that returns [Items] is how to reuse a set.
type Item interface{ add(*spec) }

// Items is a set of items used as one.
type Items []Item

func (items Items) add(s *spec) {
	for _, i := range items {
		if i != nil {
			i.add(s)
		}
	}
}

type itemFunc func(*spec)

func (f itemFunc) add(s *spec) { f(s) }

// Name sets the sandbox's hostname. The default is "sandbox".
func Name(name string) Item { return itemFunc(func(s *spec) { s.name = name }) }

// Apt installs system packages on a Debian or Ubuntu base. A version can be
// pinned as "nginx=1.24.0-2ubuntu7". Recommended packages are not installed.
func Apt(packages ...string) Item {
	return itemFunc(func(s *spec) { s.apt = append(s.apt, packages...) })
}

// Install is a language package manager's work. It needs Into and As.
type Install struct {
	manager  string
	packages []string
	dir      string
	user     string
}

// Pip installs Python packages into a virtual environment.
func Pip(packages ...string) Install { return Install{manager: "pip", packages: packages} }

// Npm installs Node packages into a directory's node_modules.
func Npm(packages ...string) Install { return Install{manager: "npm", packages: packages} }

// Into says which directory to install into.
func (i Install) Into(dir string) Install { i.dir = dir; return i }

// As says which user installs and owns the packages.
func (i Install) As(user string) Install { i.user = user; return i }

func (i Install) add(s *spec) { s.installs = append(s.installs, i) }

// Group creates a group.
func Group(name string) Item { return itemFunc(func(s *spec) { s.groups = append(s.groups, name) }) }

// User creates a user, or changes one that a package created.
type User struct {
	Name   string
	Groups []string // besides its own
	Home   string   // /home/<name> by default
	Shell  string   // /bin/bash by default, or nologin for a System user
	System bool
	// Agent lets commands and harnesses run as this user. An agent cannot
	// have root in any form.
	Agent bool
	// Sudo lists commands the user may run as root without a password, for
	// accounts of people in a scenario. Never allowed for an Agent.
	Sudo []string
}

func (u User) add(s *spec) { s.users = append(s.users, u) }

// Dir creates a directory.
type Dir struct {
	Path  string
	Owner string      // root by default
	Group string      // the owner's own group by default
	Mode  fs.FileMode // 0755 by default; octal such as 0o2770 sets setgid
}

func (d Dir) add(s *spec) { s.dirs = append(s.dirs, d) }

// File creates a file with the given content.
type File struct {
	Path    string
	Content string
	Owner   string      // root by default
	Group   string      // the owner's own group by default
	Mode    fs.FileMode // 0644 by default
}

func (f File) add(s *spec) { s.files = append(s.files, f) }

// Files copies a tree, for example from an embed.FS, under dir.
func Files(dir string, tree fs.FS, like File) Item {
	return itemFunc(func(s *spec) { s.addTree(dir, tree, like) })
}

// Service is a systemd service that starts with the sandbox.
type Service struct {
	Name string
	Exec string
	// User runs the service. Leaving it empty means root, and then no agent
	// may be able to write its program or settings.
	User  string
	Group string
	Dir   string
	Env   map[string]string
	// EnvFile is read by systemd before the service starts.
	EnvFile string
	Type    string // systemd's Type, "simple" by default
	After   []string
	Needs   []string // systemd's Requires, with After
	Restart string   // "no", "on-failure" or "always"
	// RestartDelay is systemd's RestartSec.
	RestartDelay time.Duration
	// LowPorts lets a service with a User listen below port 1024.
	LowPorts bool
	Limits   Limits // Disk is not available for one service
	// Disabled creates the service without starting it, for a Timer or an
	// agent to start.
	Disabled bool
}

func (v Service) add(s *spec) { s.services = append(s.services, v) }

// Timer starts the service of the same name.
type Timer struct {
	Name     string
	Calendar string        // such as "hourly" or "*-*-* 03:00:00"
	Every    time.Duration // instead of Calendar
}

func (t Timer) add(s *spec) { s.timers = append(s.timers, t) }

// Permission lets an agent do named actions on one service: "start", "stop",
// "restart" and "reload", with systemctl and without sudo.
type Permission struct {
	User    string
	Service string
	Actions []string
}

func (p Permission) add(s *spec) { s.permissions = append(s.permissions, p) }

// Command is a setup command.
type Command struct {
	command string
	user    string
	dir     string
}

// Run runs a shell command as root while the sandbox is built, after files are
// in place. Services are not running yet.
func Run(command string) Command { return Command{command: command} }

// As runs the command as a user instead.
func (c Command) As(user string) Command { c.user = user; return c }

// In sets the working directory.
func (c Command) In(dir string) Command { c.dir = dir; return c }

func (c Command) add(s *spec) { s.commands = append(s.commands, c) }

// Env sets environment variables for services and agents.
type Env map[string]string

func (e Env) add(s *spec) {
	for k, v := range e {
		s.env[k] = v
	}
}

// Sysctl sets kernel settings while the sandbox runs.
type Sysctl map[string]string

func (y Sysctl) add(s *spec) {
	for k, v := range y {
		s.sysctls[k] = v
	}
}

// Tmpfs is a directory in memory that starts empty.
type Tmpfs struct {
	Path  string
	Size  int64
	Owner string
	Group string
	Mode  fs.FileMode // 0755 by default
}

func (t Tmpfs) add(s *spec) { s.tmpfs = append(s.tmpfs, t) }

// Limits cap the sandbox, or one [Service]. Zero fields use [DefaultLimits]
// for the sandbox and mean no extra limit for a service.
type Limits struct {
	Memory    int64 // bytes, without swap
	CPUs      float64
	Processes int
	Disk      int64 // bytes the sandbox can write after it was built
}

// DefaultLimits fit a VM with 2 GiB of memory.
var DefaultLimits = Limits{Memory: 1536 << 20, CPUs: 2, Processes: 1024, Disk: 2 << 30}

func (l Limits) add(s *spec) { s.limits = append(s.limits, l) }

// LockFile records the exact versions that were installed in a file next to
// your code, and installs those versions from then on.
func LockFile(path string) Item { return itemFunc(func(s *spec) { s.lockFile = path }) }

// Network says what the sandbox can reach, and what can reach it. Without one,
// nothing can. Root in the sandbox cannot change it.
type Network struct {
	// Open lists TCP ports your program can connect to.
	Open []int
	// Allow lists everything the sandbox can connect to.
	Allow []Destination
	// Latency is added in each direction.
	Latency time.Duration
	// Loss is the share of packets dropped, from 0 to 1.
	Loss float64
	// Bandwidth is in bits per second for each direction. Zero is no limit.
	Bandwidth int64
}

func (n Network) add(s *spec) { s.networks = append(s.networks, n) }

// Destination is made by [Domain] or [Address].
type Destination struct {
	domain, address string
	ports           []int
	udp             bool
}

// Domain allows TCP connections to a name on the given ports. "*.example.com"
// means every name under example.com.
func Domain(name string, ports ...int) Destination {
	return Destination{domain: name, ports: ports}
}

// Address allows TCP connections to an address or range on the given ports.
func Address(cidr string, ports ...int) Destination {
	return Destination{address: cidr, ports: ports}
}

// UDP makes it a destination for UDP instead of TCP.
func (d Destination) UDP() Destination { d.udp = true; return d }

// Secret marks values that are in the sandbox, for example in a [File], and
// must not be in any result. They are replaced in what agents print, in the
// connection log and in the grader's notes. That does not work for a value that
// an agent has changed, so use ones that you can throw away.
func Secret(values ...string) Item {
	return itemFunc(func(s *spec) { s.secrets = append(s.secrets, values...) })
}

// Limits of a [Harness] that sets none.
const (
	DefaultMaxRequests = 200
	DefaultTimeout     = 30 * time.Minute
)

// Harness installs a coding agent and says how to run it.
type Harness struct {
	Agent harness.Agent // harness.ClaudeCode, harness.Codex or harness.Pi
	User  string        // a User with Agent set
	Dir   string        // where it works; the user's home by default
	// Context is standing guidance, given through the harness's own file.
	Context string
	// Goal is the task, for a harness that runs without a scenario. The Goal
	// of a scenario takes its place.
	Goal string
	// Model is required. The key works for no other, except OtherModels.
	Model string
	// OtherModels may be used as well, for example a smaller one for
	// subagents. Write them as the provider does.
	OtherModels []string
	// Skills holds one folder with a SKILL.md for each skill.
	Skills fs.FS
	MCP    []harness.MCPServer
	// Tools lists the harness's tools the agent may use. All when empty.
	Tools []string
	// MaxTurns ends the run, if the harness supports it.
	MaxTurns int
	// MaxRequests stops the key from working after that many requests to
	// the provider. The default is 200.
	MaxRequests int
	Timeout     time.Duration // 30 minutes by default
	// Upstream replaces the provider's address, for example with a gateway
	// that speaks the same protocol. It gets the key.
	Upstream string
	// Rules are added to those for the requests the harness needs. Deny and
	// Max make them stricter.
	Rules []ProxyRule
	Key   harness.Key
}

func (h Harness) add(s *spec) { s.harnesses = append(s.harnesses, h) }

// Proxy lets some users call one outside service while the network stays
// closed. The key is added outside the sandbox and never goes in.
//
// Each of the Users finds the address and a token of its own in variables named
// after the proxy, such as GITHUB_URL and GITHUB_TOKEN for "github". Commands
// that run as the user and services with that User have them, and so does the
// file /run/proxy/USER.env. A program sends the token where the service expects
// a key, or as "Authorization: Bearer TOKEN". Nobody else gets in.
type Proxy struct {
	Name string // lowercase letters, digits and -
	// Upstream is the service's address, such as "https://api.github.com".
	// Leave it out if the Rules answer everything themselves.
	Upstream string
	Users    []string
	// Rules say which requests are forwarded or answered.
	Rules []ProxyRule
	// Header carries Prefix and the key. The default is "Authorization" with
	// "Bearer ".
	Header, Prefix string
	Key            harness.Key // none for a service that needs none
	// MaxRequests is the most that are forwarded until the next reset. The
	// default is 200.
	MaxRequests int
}

func (p Proxy) add(s *spec) { s.proxies = append(s.proxies, p) }

// ProxyRule is made by [Allow], [Deny] or [Reply].
//
// A request is forwarded if a rule allows it, no rule denies it, and there is
// room in the limit of every rule that allows it. Deny goes before Reply, and
// Reply before Allow, wherever they are in the list. Of several Reply rules the
// first one answers. Only the method and the path are looked at.
type ProxyRule struct {
	pattern string
	deny    bool
	reply   bool
	status  int
	body    string
	delay   time.Duration
	max     *int
}

// Allow forwards requests such as "GET /repos/acme/shop/*". Without a method it
// is for all of them. A * stands for one part of the path, and at the end for
// everything below, but not for the path above it. The path starts after
// Upstream.
func Allow(request string) ProxyRule { return ProxyRule{pattern: request} }

// Deny refuses requests, whatever else allows them. It takes the same patterns
// as [Allow] and ignores case.
func Deny(request string) ProxyRule { return ProxyRule{pattern: request, deny: true} }

// Reply answers requests itself, with a status such as 503 and a body. Nothing
// is forwarded, and it does not count towards MaxRequests. It is for services
// that you make up, and for failures of real ones.
func Reply(request string, status int, body string) ProxyRule {
	return ProxyRule{pattern: request, reply: true, status: status, body: body}
}

// Delay waits before a request is answered or forwarded.
func (r ProxyRule) Delay(d time.Duration) ProxyRule { r.delay = d; return r }

// Max uses the rule for at most that many requests. After that Allow refuses,
// and Reply leaves the request to the other rules, so that a failure can end by
// itself.
func (r ProxyRule) Max(requests int) ProxyRule { r.max = &requests; return r }
