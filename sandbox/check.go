package sandbox

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/internal/proxy"
	"github.com/TrunchbullCI/sandspec/internal/redact"
)

// rootGroups are groups whose members can become root.
var rootGroups = []string{
	"root", "sudo", "wheel", "admin", "docker", "podman", "lxd", "incus", "incus-admin", "libvirt",
	"disk", "shadow", "kmem", "staff", "polkitd",
}

// baseNames exist on every Debian and Ubuntu base as users and groups.
var baseNames = []string{"root", "daemon", "bin", "sys", "mail", "www-data", "backup", "nobody"}

var baseGroups = append([]string{
	"nogroup", "adm", "systemd-journal", "users", "tty", "utmp", "audio", "video", "games", "man", "ssl-cert",
}, append(baseNames, rootGroups...)...)

var (
	accountRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	hostRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	unitRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)
	envRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sysctlRE  = regexp.MustCompile(`^[a-z0-9_-]+([./][A-Za-z0-9_-]+)+$`)
	packageRE = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@/._+:~\[\]<>=!,-]*$`)
	domainRE  = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*$`)
	headerRE  = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.-]*$`)
)

// managed are paths the sandbox itself controls.
var managed = []string{"/proc", "/sys", "/dev", "/run", "/etc/resolv.conf", "/etc/hosts", "/etc/hostname", "/etc/machine-id"}

func checkPath(p string) error {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\n\x00") {
		return fmt.Errorf("the path %q must be absolute, clean and not the root", p)
	}
	for _, m := range managed {
		if inside(p, m) {
			return fmt.Errorf("the path %s is managed by the sandbox", p)
		}
	}
	return nil
}

type checker struct {
	*spec
	errs   []error
	users  map[string]User
	groups map[string]bool
}

func (c *checker) fail(format string, args ...any) {
	c.errs = append(c.errs, fmt.Errorf(format, args...))
}

func (c *checker) add(what string, err error) {
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("%s: %w", what, err))
	}
}

func (c *checker) user(what, name string) {
	if _, ok := c.users[name]; !ok && !slices.Contains(baseNames, name) {
		c.fail("%s: there is no user %q; declare it with User, even if a package creates it", what, name)
	}
}

func (c *checker) group(what, name string) {
	if !c.groups[name] && !slices.Contains(baseGroups, name) {
		c.fail("%s: there is no group %q; declare it with Group, even if a package creates it", what, name)
	}
}

func (c *checker) owner(what, owner, group string) {
	if owner != "" {
		c.user(what, owner)
	}
	if group != "" {
		c.group(what, group)
	}
}

// check finds every mistake that can be found without the base image.
func (s *spec) check() error {
	c := &checker{spec: s, errs: slices.Clone(s.errs), users: map[string]User{}, groups: map[string]bool{}}
	if !hostRE.MatchString(s.name) {
		c.fail("Name %q must be 1 to 63 lowercase letters, digits or dashes", s.name)
	}
	if s.base == "" {
		c.fail("New needs a base image, such as \"ubuntu:24.04\"")
	}
	for _, v := range s.secrets {
		if len(v) < redact.MinLength {
			c.fail("Secret: a value needs at least %d characters to be found in other text", redact.MinLength)
		}
	}
	for _, p := range s.apt {
		if !packageRE.MatchString(p) {
			c.fail("Apt: %q is not a package name", p)
		}
	}
	for _, g := range s.groups {
		if !accountRE.MatchString(g) {
			c.fail("Group: %q is not a valid name", g)
		}
		c.groups[g] = true
	}
	for _, u := range s.users {
		if !accountRE.MatchString(u.Name) {
			c.fail("User: %q is not a valid name", u.Name)
		}
		if _, ok := c.users[u.Name]; ok {
			c.fail("User %q is declared twice", u.Name)
		}
		c.users[u.Name] = u
		c.groups[u.Name] = true
	}
	for _, u := range s.users {
		c.checkUser(u)
	}
	c.checkPaths()
	c.checkInstalls()
	c.checkServices()
	c.checkRest()
	c.checkHarnesses()
	c.checkProxies()
	return errors.Join(c.errs...)
}

func (c *checker) checkUser(u User) {
	what := fmt.Sprintf("User %q", u.Name)
	for _, g := range u.Groups {
		c.group(what, g)
	}
	if u.Home != "" {
		c.add(what, checkPath(u.Home))
	}
	if u.Shell != "" {
		c.add(what, checkPath(u.Shell))
	}
	for _, command := range u.Sudo {
		if !path.IsAbs(command) || strings.ContainsAny(command, "\n") {
			c.fail("%s: Sudo command %q must start with an absolute path", what, command)
		}
	}
	if len(u.Sudo) > 0 && !c.hasApt("sudo") {
		c.fail("%s: Sudo needs sandbox.Apt(\"sudo\")", what)
	}
	if !u.Agent {
		return
	}
	if u.Name == "root" {
		c.fail("%s: an agent never runs as root", what)
	}
	if len(u.Sudo) > 0 {
		c.fail("%s: an agent cannot have Sudo; allow one action with Permission instead", what)
	}
	for _, g := range u.Groups {
		if slices.Contains(rootGroups, g) {
			c.fail("%s: an agent cannot be in the group %q, which amounts to root", what, g)
		}
	}
}

// hasApt reports whether a package is declared, with or without a version.
func (s *spec) hasApt(names ...string) bool {
	return slices.ContainsFunc(s.apt, func(p string) bool {
		name, _, _ := strings.Cut(p, "=")
		return slices.Contains(names, name)
	})
}

func (c *checker) checkPaths() {
	seen := map[string]string{}
	once := func(what, p string) {
		if old, ok := seen[p]; ok {
			c.fail("%s is declared twice, as %s and %s", p, old, what)
		}
		seen[p] = what
	}
	for _, d := range c.dirs {
		c.add("Dir", checkPath(d.Path))
		c.owner("Dir "+d.Path, d.Owner, d.Group)
		once("Dir", d.Path)
	}
	for _, f := range c.files {
		c.add("File", checkPath(f.Path))
		c.owner("File "+f.Path, f.Owner, f.Group)
		once("File", f.Path)
	}
	for _, t := range c.tmpfs {
		c.add("Tmpfs", checkPath(t.Path))
		c.owner("Tmpfs "+t.Path, t.Owner, t.Group)
		once("Tmpfs", t.Path)
		if t.Size <= 0 {
			c.fail("Tmpfs %s needs a Size", t.Path)
		}
	}
}

func (c *checker) checkInstalls() {
	seen := map[string]bool{}
	for _, i := range c.installs {
		title := map[string]string{"pip": "Pip", "npm": "Npm"}[i.manager]
		what := fmt.Sprintf("%s(%s)", title, strings.Join(i.packages, ", "))
		if len(i.packages) == 0 {
			c.fail("%s() names no packages", title)
		}
		for _, p := range i.packages {
			if !packageRE.MatchString(p) {
				c.fail("%s: %q is not a package", what, p)
			}
		}
		if i.dir == "" {
			c.fail("%s: say where to install with Into(dir)", what)
		} else {
			c.add(what, checkPath(i.dir))
		}
		if i.user == "" {
			c.fail("%s: say who installs with As(user)", what)
		} else {
			c.user(what, i.user)
		}
		if seen[i.manager+i.dir] {
			c.fail("%s: %s already has a %s call; put all packages in one", what, i.dir, title)
		}
		seen[i.manager+i.dir] = true
	}
}

func (s *spec) hasService(name string) bool {
	return slices.ContainsFunc(s.services, func(v Service) bool { return v.Name == name })
}

func (c *checker) checkServices() {
	seen := map[string]bool{}
	for _, v := range c.services {
		what := fmt.Sprintf("Service %q", v.Name)
		if !unitRE.MatchString(v.Name) || strings.HasSuffix(v.Name, ".service") {
			c.fail("%s: the name must be letters, digits, _, - or ., without .service", what)
		}
		if seen[v.Name] {
			c.fail("%s is declared twice", what)
		}
		seen[v.Name] = true
		if !path.IsAbs(strings.TrimLeft(v.Exec, "-")) || strings.Contains(v.Exec, "\n") {
			c.fail("%s: Exec must start with an absolute path", what)
		}
		c.owner(what, v.User, v.Group)
		if v.Dir != "" {
			c.add(what, checkPath(v.Dir))
		}
		if v.EnvFile != "" {
			c.add(what, checkPath(v.EnvFile))
		}
		for k, value := range v.Env {
			if !envRE.MatchString(k) || strings.ContainsAny(value, "\n") {
				c.fail("%s: %q is not a usable variable", what, k)
			}
		}
		if !slices.Contains([]string{"", "simple", "exec", "forking", "oneshot", "notify"}, v.Type) {
			c.fail("%s: unknown Type %q", what, v.Type)
		}
		if !slices.Contains([]string{"", "no", "on-failure", "always"}, v.Restart) {
			c.fail("%s: Restart must be \"no\", \"on-failure\" or \"always\"", what)
		}
		for _, other := range slices.Concat(v.After, v.Needs) {
			if !strings.Contains(other, ".") && !c.hasService(other) {
				c.fail("%s: there is no service %q; for a package's own unit write %q", what, other, other+".service")
			}
		}
		if v.LowPorts && (v.User == "" || v.User == "root") {
			c.fail("%s: root can use low ports already; LowPorts needs a User", what)
		}
		if l := v.Limits; l.Memory < 0 || l.CPUs < 0 || l.Processes < 0 {
			c.fail("%s: limits must not be negative", what)
		} else if l.Disk != 0 {
			c.fail("%s: a disk limit only exists for the whole sandbox", what)
		}
		if v.User == "" || v.User == "root" {
			c.checkRootService(what, v)
		}
	}
	timers := map[string]bool{}
	for _, t := range c.timers {
		if !c.hasService(t.Name) {
			c.fail("Timer %q: there is no Service with that name", t.Name)
		}
		if (t.Calendar == "") == (t.Every == 0) || t.Every < 0 || strings.Contains(t.Calendar, "\n") {
			c.fail("Timer %q: set Calendar or Every", t.Name)
		}
		if timers[t.Name] {
			c.fail("Timer %q is declared twice", t.Name)
		}
		timers[t.Name] = true
	}
	for _, p := range c.permissions {
		if u := c.users[p.User]; !u.Agent {
			c.fail("Permission: %q is not a User with Agent set", p.User)
		}
		if !unitRE.MatchString(p.Service) {
			c.fail("Permission: %q is not a service name", p.Service)
		}
		if len(p.Actions) == 0 {
			c.fail("Permission for %q: list the Actions", p.User)
		}
		for _, a := range p.Actions {
			if !slices.Contains([]string{"start", "stop", "restart", "reload"}, a) {
				c.fail("Permission for %q: %q is not start, stop, restart or reload", p.User, a)
			}
		}
	}
}

// checkRootService finds the plain ways an agent could change what root runs.
// The same is checked on the built filesystem, for everything else.
func (c *checker) checkRootService(what string, v Service) {
	uses := append(strings.Fields(v.Exec), v.EnvFile, v.Dir)
	for _, u := range c.spec.users {
		if !u.Agent {
			continue
		}
		report := func(p, owner, group string, mode uint32) {
			if !writable(u, owner, group, mode) {
				return
			}
			for _, use := range uses {
				if use = strings.Trim(use, `"'`); path.IsAbs(use) && inside(use, p) {
					c.fail("%s runs as root and uses %s, which the agent %q can change through %s; give the service a User", what, use, u.Name, p)
					return
				}
			}
		}
		report(c.home(u.Name), u.Name, u.Name, 0o700)
		for _, d := range c.dirs {
			report(d.Path, d.Owner, cmpOr(d.Group, d.Owner), modeBits(d.Mode, 0o755))
		}
		for _, f := range c.files {
			report(f.Path, f.Owner, cmpOr(f.Group, f.Owner), modeBits(f.Mode, 0o644))
		}
		for _, i := range c.installs {
			report(i.dir, i.user, i.user, 0o755)
		}
	}
}

func writable(u User, owner, group string, mode uint32) bool {
	return owner == u.Name && mode&0o200 != 0 ||
		(group == u.Name || slices.Contains(u.Groups, group)) && mode&0o020 != 0 ||
		mode&0o002 != 0
}

func (c *checker) checkRest() {
	for _, r := range c.commands {
		what := fmt.Sprintf("Run(%q)", r.command)
		if strings.TrimSpace(r.command) == "" {
			c.fail("Run needs a command")
		}
		if r.user != "" {
			c.user(what, r.user)
		}
		if r.dir != "" {
			c.add(what, checkPath(r.dir))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.env)) {
		if !envRE.MatchString(k) || strings.ContainsAny(c.env[k], "\n") {
			c.fail("Env: %q is not a usable variable", k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.sysctls)) {
		if !sysctlRE.MatchString(k) {
			c.fail("Sysctl: %q is not a setting", k)
		}
	}
	if len(c.limits) > 1 {
		c.fail("Limits is declared %d times", len(c.limits))
	}
	if l := c.totals(); l.Memory < 64<<20 || l.CPUs <= 0 || l.Processes < 32 || l.Disk < 16<<20 {
		c.fail("Limits are too small for systemd: at least 64 MiB of memory, 32 processes and 16 MiB of disk")
	}
	if len(c.networks) > 1 {
		c.fail("Network is declared %d times; there is one for the whole sandbox", len(c.networks))
	}
	for _, n := range c.networks {
		c.add("Network", n.check())
	}
}

func (n Network) check() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	ports := func(list []int) {
		for _, p := range list {
			if p < 1 || p > 65535 {
				fail("%d is not a port", p)
			}
		}
	}
	ports(n.Open)
	for _, d := range n.Allow {
		ports(d.ports)
		switch {
		case d.domain != "":
			if !domainRE.MatchString(d.domain) {
				fail("%q is not a domain; write names in lowercase, without a scheme or path", d.domain)
			}
		default:
			if _, err := prefix(d.address); err != nil {
				fail("%q is not an address or range such as 203.0.113.0/24", d.address)
			}
		}
	}
	if n.Latency < 0 || n.Bandwidth < 0 || n.Loss < 0 || n.Loss > 1 {
		fail("Latency and Bandwidth must not be negative, and Loss must be 0 to 1")
	}
	if n.Bandwidth > 0 && n.Bandwidth < 8000 {
		fail("Bandwidth is in bits per second and must be at least 8000")
	}
	return errors.Join(errs...)
}

func prefix(s string) (netip.Prefix, error) {
	if a, err := netip.ParseAddr(s); err == nil {
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	return p.Masked(), err
}

func (c *checker) checkHarnesses() {
	seen := map[string]bool{}
	for _, h := range c.harnesses {
		if h.Agent == nil {
			c.fail("Harness needs an Agent, such as harness.ClaudeCode{Version: \"...\"}")
			continue
		}
		what := "Harness " + h.Agent.Name()
		if seen[h.Agent.Name()] {
			c.fail("%s is declared twice", what)
		}
		seen[h.Agent.Name()] = true
		if u := c.users[h.User]; !u.Agent {
			c.fail("%s: User must name a User with Agent set, not %q", what, h.User)
		}
		if h.Dir != "" {
			c.add(what, checkPath(h.Dir))
		}
		if h.Key.IsZero() {
			c.fail("%s needs a Key, such as harness.KeyFromEnv(\"ANTHROPIC_API_KEY\")", what)
		}
		if h.Upstream != "" {
			c.add(what, checkUpstream(h.Upstream))
		}
		if h.Model == "" {
			c.fail("%s needs a Model; the key works for that one only", what)
		} else if to, _, err := h.access(h.Rules); err != nil {
			c.add(what, err)
		} else {
			c.add(what, h.keepsModel(to))
		}
		if h.MaxRequests < 0 || h.MaxTurns < 0 || h.Timeout < 0 {
			c.fail("%s: limits must not be negative", what)
		}
	}
}

// keepsModel refuses rules that leave the harness without its model.
func (h Harness) keepsModel(to harness.Provider) error {
	needed, err := proxy.Parse(to.Requests[0])
	if err != nil {
		return err
	}
	parts, err := proxy.Split(needed.Path)
	if err != nil {
		return err
	}
	rules, err := wireRules(h.Rules)
	for _, r := range rules {
		if r.Deny && proxy.Matches(r, needed.Method, parts) {
			return fmt.Errorf("%s refuses %s, which it needs to reach its model", r, to.Requests[0])
		}
	}
	return err
}

func checkUpstream(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("Upstream %q is not a web address such as https://api.example.com", address)
	}
	return nil
}

func (c *checker) checkProxies() {
	taken := map[string]bool{}
	for _, h := range c.harnesses {
		if h.Agent != nil {
			taken[h.Agent.Name()] = true
		}
	}
	for _, p := range c.proxies {
		what := fmt.Sprintf("Proxy %q", p.Name)
		if !hostRE.MatchString(p.Name) || p.Name[0] <= '9' {
			c.fail("%s: Name must start with a lowercase letter and have only those, digits and -", what)
		}
		if taken[p.Name] {
			c.fail("%s: the name is used twice", what)
		}
		taken[p.Name] = true
		if p.Upstream != "" {
			c.add(what, checkUpstream(p.Upstream))
		}
		if len(p.Users) == 0 {
			c.fail("%s: list the Users who may use it", what)
		}
		for _, u := range p.Users {
			c.user(what, u)
		}
		if _, err := p.check(p.Rules); err != nil {
			c.add(what, err)
		} else if !slices.ContainsFunc(p.Rules, func(r ProxyRule) bool { return !r.deny }) {
			c.fail("%s: Rules allow or answer nothing; add one such as sandbox.Allow(\"GET /*\")", what)
		}
		if p.MaxRequests < 0 {
			c.fail("%s: MaxRequests must not be negative", what)
		}
		if p.Header != "" && !headerRE.MatchString(p.Header) || strings.ContainsAny(p.Prefix, "\r\n") {
			c.fail("%s: Header %q and Prefix %q cannot carry a key", what, p.Header, p.Prefix)
		}
		if p.Header == "" && p.Prefix != "" {
			c.fail("%s: Prefix needs a Header", what)
		}
		for _, end := range []string{"_URL", "_TOKEN"} {
			if name := strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_")) + end; c.env[name] != "" {
				c.fail("%s sets the variable %s, which Env declares too", what, name)
			}
		}
	}
}
