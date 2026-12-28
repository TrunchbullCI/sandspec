// Package sandbox declares a Linux sandbox and runs it on a throwaway VM.
//
// [New] takes a base image and items: packages, users, files, systemd
// services, network rules, coding agents. [Sandbox.Up] builds it as root,
// boots systemd in it and checks that it matches. Agents then work in it as
// ordinary users. Root belongs to setup and never to an agent.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
)

// Sandbox is a declaration. It does nothing by itself.
type Sandbox struct{ spec spec }

// New declares a sandbox on a base image, such as "ubuntu:24.04". Items can be
// in any order.
func New(base string, items ...Item) *Sandbox {
	s := &Sandbox{spec{
		base: base, name: "sandbox", env: map[string]string{}, sysctls: map[string]string{},
	}}
	Items(items).add(&s.spec)
	return s
}

// With returns a copy with more items, for example a different harness.
func (s *Sandbox) With(items ...Item) *Sandbox {
	c := &Sandbox{s.spec.clone()}
	Items(items).add(&c.spec)
	return c
}

// Name is the sandbox's hostname, which also names it on a host.
func (s *Sandbox) Name() string { return s.spec.name }

// Harnesses names the declared harnesses.
func (s *Sandbox) Harnesses() []string {
	var names []string
	for _, h := range s.spec.harnesses {
		names = append(names, h.Agent.Name())
	}
	return names
}

// Harness returns the declared harness with that name.
func (s *Sandbox) Harness(name string) (Harness, bool) {
	for _, h := range s.spec.harnesses {
		if h.Agent != nil && h.Agent.Name() == name {
			return h, true
		}
	}
	return Harness{}, false
}

// Without returns a copy without the harnesses of those names.
func (s *Sandbox) Without(harnesses ...string) *Sandbox {
	c := &Sandbox{s.spec.clone()}
	c.spec.harnesses = slices.DeleteFunc(c.spec.harnesses, func(h Harness) bool {
		return h.Agent != nil && slices.Contains(harnesses, h.Agent.Name())
	})
	return c
}

// Limits returns the limits of the whole sandbox, defaults included.
func (s *Sandbox) Limits() Limits { return s.spec.totals() }

// OpenPorts returns the ports in Network.Open.
func (s *Sandbox) OpenPorts() []int { return slices.Clone(s.spec.network().Open) }

// Secrets returns the values marked with [Secret].
func (s *Sandbox) Secrets() []string { return slices.Clone(s.spec.secrets) }

// LockedFor reports whether the lock file fixes the base image and all packages
// for an architecture. Harnesses do not count, because they have an exact
// version anyway.
func (s *Sandbox) LockedFor(arch string) bool {
	if s.spec.lockFile == "" {
		return false
	}
	locks, err := readLock(s.spec.lockFile)
	if err != nil {
		return false
	}
	requests, err := s.Without(s.Harnesses()...).spec.requests(arch)
	for name, request := range requests {
		if _, ok := locks[arch].get(name, request); !ok {
			return false
		}
	}
	return err == nil
}

// Lock returns the lock file without the entries of harnesses, or nothing if
// there is none.
func (s *Sandbox) Lock() ([]byte, error) {
	locks, err := readLock(s.spec.lockFile)
	if err != nil || len(locks) == 0 {
		return nil, err
	}
	for _, set := range locks {
		maps.DeleteFunc(set, func(name string, _ lockEntry) bool { return strings.HasPrefix(name, "harness:") })
	}
	return json.Marshal(locks)
}

// Agents names the users that an agent may be.
func (s *Sandbox) Agents() []string {
	var names []string
	for _, u := range s.spec.users {
		if u.Agent {
			names = append(names, u.Name)
		}
	}
	return names
}

// Check finds mistakes without running anything. The error lists all of them.
func (s *Sandbox) Check() error {
	_, err := s.spec.compile("amd64", nil)
	return err
}

// Host is a throwaway Linux VM with the simbox helper on it.
type Host interface {
	// Connect returns a connection to "simbox connect" on the VM.
	Connect(context.Context) (io.ReadWriteCloser, error)
}

type spec struct {
	name, base  string
	apt         []string
	installs    []Install
	groups      []string
	users       []User
	dirs        []Dir
	files       []File
	services    []Service
	timers      []Timer
	permissions []Permission
	commands    []Command
	env         map[string]string
	sysctls     map[string]string
	tmpfs       []Tmpfs
	limits      []Limits
	networks    []Network
	harnesses   []Harness
	proxies     []Proxy
	secrets     []string
	lockFile    string
	errs        []error
}

func (s spec) clone() spec {
	s.apt = slices.Clone(s.apt)
	s.installs = slices.Clone(s.installs)
	s.groups = slices.Clone(s.groups)
	s.users = slices.Clone(s.users)
	s.dirs = slices.Clone(s.dirs)
	s.files = slices.Clone(s.files)
	s.services = slices.Clone(s.services)
	s.timers = slices.Clone(s.timers)
	s.permissions = slices.Clone(s.permissions)
	s.commands = slices.Clone(s.commands)
	s.env = maps.Clone(s.env)
	s.sysctls = maps.Clone(s.sysctls)
	s.tmpfs = slices.Clone(s.tmpfs)
	s.limits = slices.Clone(s.limits)
	s.networks = slices.Clone(s.networks)
	s.harnesses = slices.Clone(s.harnesses)
	s.proxies = slices.Clone(s.proxies)
	s.secrets = slices.Clone(s.secrets)
	s.errs = slices.Clone(s.errs)
	return s
}

func (s *spec) addTree(dir string, tree fs.FS, like File) {
	found := false
	err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(tree, name)
		f := like
		f.Path, f.Content = path.Join(dir, name), string(data)
		s.files = append(s.files, f)
		found = true
		return err
	})
	if err == nil && !found {
		err = errors.New("the tree has no files")
	}
	if err != nil {
		s.errs = append(s.errs, errors.New("Files "+dir+": "+err.Error()))
	}
}

func inside(name, dir string) bool {
	return name == dir || dir == "/" || strings.HasPrefix(name, dir+"/")
}
