package wire

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Plan is a checked declaration, compiled into what the helper has to do.
type Plan struct {
	Name string `json:"name"`
	Base string `json:"base"`
	// Needs are tools the base image or an Apt package must provide.
	Needs   []Need            `json:"needs,omitempty"`
	Stages  []Stage           `json:"stages"`
	Agents  []string          `json:"agents,omitempty"`
	Checks  []Check           `json:"checks,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Sysctls map[string]string `json:"sysctls,omitempty"`
	Tmpfs   []Tmpfs           `json:"tmpfs,omitempty"`
	Limits  Limits            `json:"limits"`
	Network Network           `json:"network"`
	Proxies []Proxy           `json:"proxies,omitempty"`
	// CPULimits is set when a service has a CPU limit, which needs the
	// controller in cgroup v2.
	CPULimits bool `json:"cpu_limits,omitempty"`
}

// Need is one tool that must exist before language packages are installed.
type Need struct {
	Paths    []string `json:"paths"`    // any of these in the base is enough
	Packages []string `json:"packages"` // or any of these from Apt
	Message  string   `json:"message"`
}

// Stage becomes one filesystem layer.
type Stage struct {
	Name string `json:"name"`
	// Request identifies the layer together with everything below it.
	Request string `json:"request"`
	Steps   []Step `json:"steps"`
	// Locked holds the records this layer must have. When a layer built
	// without a lock already has them, it is used.
	Locked map[string]string `json:"locked,omitempty"`
}

// Step is one action of a build. Exactly one of Exec, File and Package is set.
type Step struct {
	Label   string   `json:"label"`
	Exec    *Exec    `json:"exec,omitempty"`
	File    *File    `json:"file,omitempty"`
	Package *Package `json:"package,omitempty"`
	// Record stores the output of Exec under this name.
	Record string `json:"record,omitempty"`
}

// Exec runs a command.
type Exec struct {
	Args []string          `json:"args"`
	User string            `json:"user,omitempty"` // root when empty
	Dir  string            `json:"dir,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	// Input is written to standard input by a build. A live command gets
	// the rest of its request instead.
	Input []byte `json:"input,omitempty"`
	// Kind is "agent" or "harness" for output that belongs in the run log.
	Kind string `json:"kind,omitempty"`
	// Timeout kills the command. Zero means no limit.
	Timeout time.Duration `json:"timeout,omitempty"`
	// Token works for Proxy, as User, for as long as the command runs. Env
	// has it too.
	Token string `json:"token,omitempty"`
	Proxy string `json:"proxy,omitempty"`
}

// File is a file, a directory or a symbolic link.
type File struct {
	Path  string `json:"path"`
	Data  []byte `json:"data,omitempty"`
	Dir   bool   `json:"dir,omitempty"`
	Link  string `json:"link,omitempty"`
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	Mode  uint32 `json:"mode,omitempty"` // with the setuid, setgid and sticky bits of chmod
}

// Package is a tarball that holds a program for this architecture. It comes
// from the npm registry, or from URL when that is set.
type Package struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"url,omitempty"`
	Sums    string `json:"sums,omitempty"` // address of a list of sha256 sums
	// Integrity is checked against the published one when set.
	Integrity string `json:"integrity,omitempty"`
	Record    string `json:"record"`
	// Strip is removed from the start of each path. Other files are skipped.
	Strip string `json:"strip"`
	Into  string `json:"into"`
}

// Check compares one thing with the declaration after the sandbox started.
type Check struct {
	Kind string `json:"kind"` // user, group, file, package, service, sysctl, harness
	Name string `json:"name"`
	// Want depends on Kind.
	Want map[string]string `json:"want,omitempty"`
	File *File             `json:"file,omitempty"`
}

// Tmpfs is a directory kept in memory.
type Tmpfs struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	Mode  uint32 `json:"mode"`
}

// Limits cap the whole sandbox.
type Limits struct {
	Memory    int64   `json:"memory"`
	CPUs      float64 `json:"cpus"`
	Processes int     `json:"processes"`
	Disk      int64   `json:"disk"`
}

// Network says what the sandbox may reach and how good the connection is.
type Network struct {
	Open      []int         `json:"open,omitempty"`
	Allow     []Destination `json:"allow,omitempty"`
	Latency   time.Duration `json:"latency,omitempty"`   // added in each direction
	Loss      float64       `json:"loss,omitempty"`      // of packets, 0 to 1
	Bandwidth int64         `json:"bandwidth,omitempty"` // bits per second in each direction
}

// Destination is a domain or an address range.
type Destination struct {
	Domain  string `json:"domain,omitempty"`  // "*.x" matches names under x
	Address string `json:"address,omitempty"` // CIDR
	Ports   []int  `json:"ports,omitempty"`   // all when empty
	UDP     bool   `json:"udp,omitempty"`
}

// Connection is one line of the connection log.
type Connection struct {
	Time     time.Time `json:"time"`
	Protocol string    `json:"protocol"` // tcp, udp, dns, icmp, ...
	Address  string    `json:"address,omitempty"`
	Port     int       `json:"port,omitempty"`
	Name     string    `json:"name,omitempty"`
	Allowed  bool      `json:"allowed"`
	Reason   string    `json:"reason,omitempty"`
	// These are set for requests to a proxy.
	Method string `json:"method,omitempty"`
	User   string `json:"user,omitempty"`
	Rule   string `json:"rule,omitempty"` // that allowed or answered it
	// Status is set when a rule answered and nothing was forwarded.
	Status int `json:"status,omitempty"`
}

// Proxy stands for one outside service and adds a key to its requests.
type Proxy struct {
	Name string `json:"name"`
	Port int    `json:"port"` // on the gateway
	// Upstream is the service's base address.
	Upstream string `json:"upstream"`
	Rules    []Rule `json:"rules"`
	// Header carries Prefix and the key.
	Header string `json:"header"`
	Prefix string `json:"prefix,omitempty"`
	// Requests is the most that are forwarded until the next reset.
	Requests int `json:"requests"`
	// Models are the only ones a request may name. Without any, requests
	// are not read.
	Models []string `json:"models,omitempty"`
	// Users get a token when the sandbox starts. A harness gets one for each
	// run instead.
	Users []string `json:"users,omitempty"`
	// Key is sent separately from the cached plan and never written to disk.
	Key string `json:"key,omitempty"`
}

// Rule allows, refuses or answers requests by method and path.
type Rule struct {
	Method string `json:"method,omitempty"` // any when empty
	// Path is plain. A * is one part of it, or everything below at the end.
	Path     string `json:"path"`
	Deny     bool   `json:"deny,omitempty"`
	Requests int    `json:"requests,omitempty"` // no limit of its own when 0
	// Status, when set, is the answer, with Body. Nothing is forwarded.
	Status int           `json:"status,omitempty"`
	Body   string        `json:"body,omitempty"`
	Delay  time.Duration `json:"delay,omitempty"` // before the answer or before forwarding
}

func (r Rule) String() string {
	s := "Allow "
	if r.Deny {
		s = "Deny "
	}
	if r.Status != 0 {
		s = fmt.Sprintf("Reply %d ", r.Status)
	}
	if r.Method != "" {
		s += r.Method + " "
	}
	return s + r.Path
}

// ProxyRules replaces the rules of one proxy.
type ProxyRules struct {
	Name  string `json:"name"`
	Rules []Rule `json:"rules"`
}

// AccessDir holds a file for each user of a proxy, with its address and token
// as variables.
const AccessDir = "/run/proxy"

// Addresses on the sandbox's only link.
const (
	Gateway  = "10.77.0.1"
	Address  = "10.77.0.2"
	Gateway6 = "fd77::1"
	Address6 = "fd77::2"
)

// Info describes the machine and the sandbox on it.
type Info struct {
	Version  string         `json:"version"`
	Arch     string         `json:"arch"`
	Kernel   string         `json:"kernel"`
	Expires  time.Time      `json:"expires"`
	Sandbox  string         `json:"sandbox,omitempty"`  // name of the running one
	Requests map[string]int `json:"requests,omitempty"` // forwarded by each proxy
	// These logs were full, and their end is missing.
	RunsCut        bool `json:"runs_cut,omitempty"`
	ConnectionsCut bool `json:"connections_cut,omitempty"`
}

// Ready describes a sandbox that matches its declaration.
type Ready struct {
	Base    string            `json:"base"` // with its digest
	Arch    string            `json:"arch"`
	Records map[string]string `json:"records,omitempty"`
	// Tokens are those of the proxies' users, to keep them out of results.
	Tokens []string `json:"tokens,omitempty"`
	// Built counts the layers that were not cached.
	Built    int             `json:"built"`
	Build    time.Duration   `json:"build"`
	Boot     time.Duration   `json:"boot"`
	Verify   time.Duration   `json:"verify"`
	Warnings []string        `json:"warnings,omitempty"`
	Enforced json.RawMessage `json:"enforced,omitempty"`
}

// UpRequest starts a sandbox, replacing the one that runs.
type UpRequest struct {
	Plan Plan          `json:"plan"`
	TTL  time.Duration `json:"ttl"`
}

// Progress is one line of the answer to a request that takes a while.
type Progress struct {
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
	Ready *Ready `json:"ready,omitempty"`
}

// Ask is a request for pages of a web server in the sandbox.
type Ask struct {
	Port  int      `json:"port"`
	Paths []string `json:"paths"`
	// Every is the time from the start to the first request, and from each
	// request to the next. Zero is for a single one, made at once.
	Every time.Duration `json:"every,omitempty"`
	Limit time.Duration `json:"limit,omitempty"` // for each answer
	Body  int           `json:"body"`            // bytes of each to send
}

// Answer is one line of the answer to an Ask, in any order.
type Answer struct {
	N      int           `json:"n"` // index of the path
	Took   time.Duration `json:"took"`
	Status int           `json:"status,omitempty"`
	Header http.Header   `json:"header,omitempty"`
	Body   []byte        `json:"body,omitempty"`
	Error  string        `json:"error,omitempty"`
	// Lost is set when there was no room to keep it for a slow connection.
	Lost bool `json:"lost,omitempty"`
}

// Chunk is one line of a running command's answer.
type Chunk struct {
	Out      []byte          `json:"out,omitempty"`
	Err      []byte          `json:"err,omitempty"`
	Enforced json.RawMessage `json:"enforced,omitempty"`
	Exit     json.RawMessage `json:"exit,omitempty"`
	Error    string          `json:"error,omitempty"`
}
