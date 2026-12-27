package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/internal/proxy"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const proxyPort = 8100

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// modeBits reads a mode written in octal, as for chmod, or with Go's flags.
func modeBits(m, fallback fs.FileMode) uint32 {
	if m == 0 {
		m = fallback
	}
	bits := uint32(m) & 0o7777
	for flag, bit := range map[fs.FileMode]uint32{fs.ModeSetuid: 0o4000, fs.ModeSetgid: 0o2000, fs.ModeSticky: 0o1000} {
		if m&flag != 0 {
			bits |= bit
		}
	}
	return bits
}

func (s *spec) home(name string) string {
	for _, u := range s.users {
		if u.Name == name && u.Home != "" {
			return u.Home
		}
	}
	return "/home/" + name
}

func (s *spec) totals() Limits {
	l := DefaultLimits
	if len(s.limits) > 0 {
		set := s.limits[0]
		if set.Memory != 0 {
			l.Memory = set.Memory
		}
		if set.CPUs != 0 {
			l.CPUs = set.CPUs
		}
		if set.Processes != 0 {
			l.Processes = set.Processes
		}
		if set.Disk != 0 {
			l.Disk = set.Disk
		}
	}
	return l
}

// compile checks the declaration and turns it into a plan for one
// architecture. Versions come from the lock where it has them.
func (s *spec) compile(arch string, lock lockSet) (*wire.Plan, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	p := &wire.Plan{
		Name: s.name, Base: s.base, Env: s.env, Sysctls: s.sysctls,
		Limits: wire.Limits(s.totals()), Network: s.network().wire(),
	}
	if base, ok := lock.get("base", s.base); ok {
		p.Base = base[0]
	}
	for _, u := range s.users {
		if u.Agent {
			p.Agents = append(p.Agents, u.Name)
		}
	}
	for _, t := range s.tmpfs {
		p.Tmpfs = append(p.Tmpfs, wire.Tmpfs{
			Path: t.Path, Size: t.Size, Owner: t.Owner, Group: cmpOr(t.Group, t.Owner), Mode: modeBits(t.Mode, 0o755),
		})
	}
	for _, v := range s.services {
		p.CPULimits = p.CPULimits || v.Limits.CPUs > 0
	}
	accounts, err := s.accounts(arch, lock)
	if err != nil {
		return nil, err
	}
	content, err := s.content(p)
	if err != nil {
		return nil, err
	}
	if err := s.addProxies(p); err != nil {
		return nil, err
	}
	p.Stages = []wire.Stage{s.system(lock), accounts, content}
	s.needs(p)
	p.Checks = s.checks(p)
	return p, nil
}

func (s *spec) network() Network {
	if len(s.networks) == 0 {
		return Network{}
	}
	return s.networks[0]
}

func (n Network) wire() wire.Network {
	w := wire.Network{Open: n.Open, Latency: n.Latency, Loss: n.Loss, Bandwidth: n.Bandwidth}
	for _, d := range n.Allow {
		to := wire.Destination{Domain: d.domain, Ports: d.ports, UDP: d.udp}
		if d.domain == "" {
			p, _ := prefix(d.address) // checked before
			to.Address = p.String()
		}
		w.Allow = append(w.Allow, to)
	}
	return w
}

func (s *spec) needs(p *wire.Plan) {
	add := func(paths, packages []string, message string) {
		p.Needs = append(p.Needs, wire.Need{Paths: paths, Packages: packages, Message: message})
	}
	apt := func(names ...string) []string {
		var got []string
		for _, n := range names {
			if s.hasApt(n) {
				got = append(got, n)
			}
		}
		return got
	}
	for _, i := range s.installs {
		switch i.manager {
		case "pip":
			add([]string{"/usr/local/bin/python3"}, apt("python3-venv", "python3-full"),
				"Pip needs Python with venv, which the base image does not have; add sandbox.Apt(\"python3-venv\")")
		case "npm":
			add([]string{"/usr/local/bin/npm", "/usr/bin/npm"}, apt("npm"),
				"Npm needs npm, which the base image does not have; add sandbox.Apt(\"npm\")")
		}
	}
}

func hash(parts ...any) string {
	data, err := json.Marshal(parts)
	if err != nil {
		panic(err) // only plain values are hashed
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

func shell(label, script string) wire.Step {
	return wire.Step{Label: label, Exec: &wire.Exec{Args: []string{"/bin/sh", "-ec", script}}}
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func quoteAll(list []string) string {
	var out []string
	for _, s := range list {
		out = append(out, quote(s))
	}
	return strings.Join(out, " ")
}

func file(p, content string) wire.Step {
	return wire.Step{Label: "write " + p, File: &wire.File{Path: p, Data: []byte(content), Mode: 0o644}}
}

func link(p, target string) wire.Step {
	return wire.Step{Label: "link " + p, File: &wire.File{Path: p, Link: target}}
}

const aptRecord = "apt"

// system installs the declared packages and what the sandbox itself needs.
func (s *spec) system(lock lockSet) wire.Stage {
	packages := append([]string{"systemd", "systemd-sysv", "dbus", "ca-certificates"}, s.apt...)
	if len(s.permissions) > 0 {
		packages = append(packages, "polkitd")
	}
	slices.Sort(packages)
	packages = slices.Compact(packages)
	st := wire.Stage{Name: "system packages", Request: hash("apt", packages)}
	install := packages
	if lines, ok := lock.get(aptRecord, st.Request); ok {
		install = lines
		st.Locked = map[string]string{aptRecord: strings.Join(lines, "\n")}
	}
	const guard = "/usr/sbin/policy-rc.d"
	get := "DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3"
	st.Steps = []wire.Step{
		// Packages must not start services during the build.
		{Label: "hold services", File: &wire.File{Path: guard, Data: []byte("#!/bin/sh\nexit 101\n"), Mode: 0o755}},
		shell("read the package lists", get+" update"),
		shell("install "+strings.Join(packages, " "),
			get+" install -y --no-install-recommends --allow-downgrades "+quoteAll(install)),
		shell("clean up", "rm -f "+guard+"; rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin /var/cache/apt/archives/*.deb"),
		{Label: "record versions", Record: aptRecord, Exec: &wire.Exec{
			Args: []string{"/usr/bin/dpkg-query", "-W", "-f", "${Package}=${Version}\n"},
		}},
	}
	return st
}

// accounts creates groups, users and directories, then what users install.
func (s *spec) accounts(arch string, lock lockSet) (wire.Stage, error) {
	st := wire.Stage{Name: "accounts and language packages", Locked: map[string]string{}}
	add := func(steps ...wire.Step) { st.Steps = append(st.Steps, steps...) }
	for _, g := range slices.Compact(slices.Sorted(slices.Values(s.groups))) {
		add(shell("group "+g, "groupadd -f "+quote(g)))
	}
	for _, u := range s.users {
		add(shell("user "+u.Name, s.userScript(u)))
	}
	dirs := slices.Clone(s.dirs)
	slices.SortFunc(dirs, func(a, b Dir) int { return strings.Compare(a.Path, b.Path) })
	for _, d := range dirs {
		add(wire.Step{Label: "directory " + d.Path, File: &wire.File{
			Path: d.Path, Dir: true, Owner: d.Owner, Group: cmpOr(d.Group, d.Owner), Mode: modeBits(d.Mode, 0o755),
		}})
	}
	// What was asked for, so that a lock does not change the identity.
	requested := []any{"accounts", st.Steps}
	for _, i := range s.installs {
		request := hash(i.manager, i.packages, i.dir, i.user)
		record := i.manager + ":" + i.dir
		lines, locked := lock.get(record, request)
		if locked {
			st.Locked[record] = strings.Join(lines, "\n")
		}
		steps, err := s.install(i, record, lines)
		if err != nil {
			return st, err
		}
		requested = append(requested, request)
		add(steps...)
	}
	for _, h := range s.harnesses {
		what := "Harness " + h.Agent.Name()
		pkg, err := h.Agent.Install(arch)
		if err != nil {
			return st, fmt.Errorf("%s: %w", what, err)
		}
		if !versionRE.MatchString(pkg.Version) {
			return st, fmt.Errorf("%s needs an exact Version such as \"1.2.3\", not %q", what, pkg.Version)
		}
		request, record := hash(pkg), "harness:"+h.Agent.Name()
		step := wire.Package{
			Name: pkg.Name, Version: pkg.Version, URL: pkg.URL, Sums: pkg.Sums, Strip: pkg.Strip, Into: pkg.Into, Record: record,
		}
		if lines, ok := lock.get(record, request); ok {
			step.Integrity = lines[0]
			st.Locked[record] = lines[0]
		}
		requested = append(requested, request)
		add(wire.Step{Label: "install " + pkg.Name + " " + pkg.Version, Package: &step})
	}
	st.Request = hash(requested)
	return st, nil
}

func (s *spec) userScript(u User) string {
	shellPath := u.Shell
	if shellPath == "" {
		shellPath = "/bin/bash"
		if u.System {
			shellPath = "/usr/sbin/nologin"
		}
	}
	name, home := quote(u.Name), s.home(u.Name)
	change, create := "", "useradd -m -d "+quote(home)
	if u.System {
		create += " -r"
	}
	create += " -s " + quote(shellPath)
	if u.Shell != "" {
		change += " -s " + quote(u.Shell)
	}
	if u.Home != "" {
		change += " -d " + quote(u.Home)
	}
	if len(u.Groups) > 0 {
		groups := quote(strings.Join(u.Groups, ","))
		change += " -a -G " + groups
		create += " -G " + groups
	}
	update := ":"
	if change != "" {
		update = "usermod" + change + " " + name
	}
	return fmt.Sprintf(`if getent passwd %[1]s >/dev/null; then
  %[2]s
else
  mkdir -p %[3]s
  own=-U; if getent group %[1]s >/dev/null; then own="-g %[1]s"; fi
  %[4]s $own %[1]s
fi`, name, update, quote(path.Dir(home)), create)
}

func (s *spec) install(i Install, record string, locked []string) ([]wire.Step, error) {
	as := func(label, script string) wire.Step {
		st := shell(label, script)
		st.Exec.User, st.Exec.Dir = i.user, i.dir
		return st
	}
	steps := []wire.Step{{Label: "directory " + i.dir, File: &wire.File{
		Path: i.dir, Dir: true, Owner: i.user, Group: i.user, Mode: 0o755,
	}}}
	what := i.manager + " install " + strings.Join(i.packages, " ")
	switch i.manager {
	case "pip":
		pip := quote(i.dir + "/bin/pip")
		command := pip + " install --no-cache-dir --disable-pip-version-check "
		if locked != nil {
			command += "--no-deps " + quoteAll(locked)
		} else {
			command += quoteAll(i.packages)
		}
		steps = append(steps, as("create "+i.dir, "python3 -m venv "+quote(i.dir)), as(what, command))
		st := as("record versions", pip+" freeze --disable-pip-version-check")
		st.Record = record
		return append(steps, st), nil
	case "npm":
		if locked == nil {
			steps = append(steps, as(what, "npm install --no-audit --no-fund --omit=dev "+quoteAll(i.packages)))
		} else {
			text := strings.Join(locked, "\n") + "\n"
			var l struct {
				Packages map[string]struct {
					Dependencies map[string]string `json:"dependencies"`
				} `json:"packages"`
			}
			if err := json.Unmarshal([]byte(text), &l); err != nil {
				return nil, fmt.Errorf("lock file: %s: %w", record, err)
			}
			manifest, _ := json.Marshal(map[string]any{"dependencies": l.Packages[""].Dependencies})
			for name, data := range map[string]string{"package.json": string(manifest), "package-lock.json": text} {
				st := file(path.Join(i.dir, name), data)
				st.File.Owner, st.File.Group = i.user, i.user
				steps = append(steps, st)
			}
			steps = append(steps, as(what+" from the lock", "npm ci --no-audit --no-fund --omit=dev"))
		}
		st := as("record versions", "cat package-lock.json")
		st.Record = record
		return append(steps, st), nil
	}
	return nil, fmt.Errorf("unknown package manager %q", i.manager)
}

// masked units have no place in a sandbox, or would be a way around it: a
// login session or user manager is not under the agent's restrictions.
var masked = []string{
	"systemd-logind.service", "user@.service", "console-getty.service", "getty@.service",
	"systemd-networkd.service", "systemd-networkd.socket", "systemd-resolved.service", "systemd-timesyncd.service",
	"apt-daily.timer", "apt-daily-upgrade.timer", "e2scrub_all.timer", "fstrim.timer", "motd-news.timer", "dpkg-db-backup.timer",
}

// content writes files and units, then runs the setup commands.
func (s *spec) content(p *wire.Plan) (wire.Stage, error) {
	st := wire.Stage{Name: "files and services"}
	add := func(steps ...wire.Step) { st.Steps = append(st.Steps, steps...) }
	for _, unit := range masked {
		add(link("/etc/systemd/system/"+unit, "/dev/null"))
	}
	if len(s.env) > 0 {
		var lines, quoted []string
		for _, k := range slices.Sorted(maps.Keys(s.env)) {
			lines = append(lines, k+"="+s.env[k])
			quoted = append(quoted, unitQuote(k+"="+s.env[k]))
		}
		add(file("/etc/environment", strings.Join(lines, "\n")+"\n"),
			file("/etc/systemd/system.conf.d/simbox.conf", "[Manager]\nDefaultEnvironment="+strings.Join(quoted, " ")+"\n"))
	}
	for i, h := range s.harnesses {
		if err := s.harnessFiles(p, i, h, add); err != nil {
			return st, err
		}
	}
	for _, f := range s.files {
		add(wire.Step{Label: "write " + f.Path, File: &wire.File{
			Path: f.Path, Data: []byte(f.Content), Owner: f.Owner, Group: cmpOr(f.Group, f.Owner), Mode: modeBits(f.Mode, 0o644),
		}})
	}
	for _, u := range s.users {
		if len(u.Sudo) > 0 {
			f := file("/etc/sudoers.d/"+u.Name, u.Name+" ALL=(root) NOPASSWD: "+strings.Join(u.Sudo, ", ")+"\n")
			f.File.Mode = 0o440
			add(f, shell("check sudo rules", "visudo -cq"))
		}
	}
	var enable []string
	for _, v := range s.services {
		add(file("/etc/systemd/system/"+v.Name+".service", v.unit(s.access(cmpOr(v.User, "root"))...)))
		if !v.Disabled && !slices.ContainsFunc(s.timers, func(t Timer) bool { return t.Name == v.Name }) {
			enable = append(enable, v.Name+".service")
		}
	}
	for _, t := range s.timers {
		add(file("/etc/systemd/system/"+t.Name+".timer", t.unit()))
		enable = append(enable, t.Name+".timer")
	}
	if len(s.permissions) > 0 {
		add(file("/etc/polkit-1/rules.d/00-simbox.rules", s.polkit(p.Agents)))
	}
	for _, r := range s.commands {
		c := shell("run "+r.command, r.command)
		c.Exec.User, c.Exec.Dir, c.Exec.Env = r.user, r.dir, s.env
		add(c)
	}
	if len(enable) > 0 {
		add(shell("enable services", "systemctl enable "+quoteAll(enable)))
	}
	st.Request = hash(st.Steps)
	return st, nil
}

// unitQuote quotes one value for a systemd unit, where % and \ are special.
func unitQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
}

func unitNames(names []string) string {
	var out []string
	for _, n := range names {
		if !strings.Contains(n, ".") {
			n += ".service"
		}
		out = append(out, n)
	}
	return strings.Join(out, " ")
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "s" }

func (v Service) unit(envFiles ...string) string {
	var b strings.Builder
	line := func(key, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s=%s\n", key, value)
		}
	}
	b.WriteString("[Unit]\n")
	line("Description", v.Name)
	line("After", unitNames(slices.Concat(v.After, v.Needs)))
	line("Requires", unitNames(v.Needs))
	b.WriteString("\n[Service]\n")
	line("Type", v.Type)
	line("ExecStart", v.Exec)
	line("User", v.User)
	line("Group", v.Group)
	line("WorkingDirectory", v.Dir)
	for _, k := range slices.Sorted(maps.Keys(v.Env)) {
		line("Environment", unitQuote(k+"="+v.Env[k]))
	}
	line("EnvironmentFile", v.EnvFile)
	for _, f := range envFiles {
		line("EnvironmentFile", f)
	}
	line("Restart", v.Restart)
	if v.RestartDelay > 0 {
		line("RestartSec", seconds(v.RestartDelay))
	}
	if v.User != "" && v.User != "root" {
		// Whoever takes over this service gets its user and nothing more.
		line("NoNewPrivileges", "yes")
	}
	if v.LowPorts {
		line("AmbientCapabilities", "CAP_NET_BIND_SERVICE")
	}
	if v.Limits.Memory > 0 {
		line("MemoryMax", strconv.FormatInt(v.Limits.Memory, 10))
	}
	if v.Limits.CPUs > 0 {
		line("CPUQuota", strconv.FormatFloat(v.Limits.CPUs*100, 'f', -1, 64)+"%")
	}
	if v.Limits.Processes > 0 {
		line("TasksMax", strconv.Itoa(v.Limits.Processes))
	}
	b.WriteString("\n[Install]\nWantedBy=multi-user.target\n")
	return b.String()
}

func (t Timer) unit() string {
	when := "OnCalendar=" + t.Calendar
	if t.Every > 0 {
		when = "OnActiveSec=" + seconds(t.Every) + "\nOnUnitActiveSec=" + seconds(t.Every)
	}
	return "[Unit]\nDescription=" + t.Name + "\n\n[Timer]\n" + when + "\nAccuracySec=1s\n\n[Install]\nWantedBy=timers.target\n"
}

// polkit allows the declared actions and refuses agents everything else.
func (s *spec) polkit(agents []string) string {
	allowed := map[string]map[string][]string{}
	for _, p := range s.permissions {
		if allowed[p.User] == nil {
			allowed[p.User] = map[string][]string{}
		}
		unit := unitNames([]string{p.Service})
		allowed[p.User][unit] = append(allowed[p.User][unit], p.Actions...)
	}
	table, _ := json.Marshal(allowed)
	names, _ := json.Marshal(agents)
	return `polkit.addRule(function(action, subject) {
  var agents = ` + string(names) + `;
  var allowed = ` + string(table) + `;
  if (agents.indexOf(subject.user) < 0) return polkit.Result.NOT_HANDLED;
  if (action.id == "org.freedesktop.systemd1.manage-units") {
    var actions = (allowed[subject.user] || {})[action.lookup("unit")] || [];
    if (actions.indexOf(action.lookup("verb")) >= 0) return polkit.Result.YES;
  }
  return polkit.Result.NO;
});
`
}

// job is what a harness needs to know to run once.
func (s *spec) job(i int, h Harness) (harness.Job, error) {
	pkg, err := h.Agent.Install("amd64") // only for the program's path
	return harness.Job{
		Home: s.home(h.User), Dir: cmpOr(h.Dir, s.home(h.User)), Context: h.Context, Goal: h.Goal, Model: h.Model, OtherModels: h.OtherModels,
		Skills: h.Skills, MCP: h.MCP, Tools: h.Tools, MaxTurns: h.MaxTurns,
		Proxy: fmt.Sprintf("http://%s:%d", wire.Gateway, proxyPort+i), Program: pkg.Program,
	}, err
}

func (s *spec) harnessFiles(p *wire.Plan, i int, h Harness, add func(...wire.Step)) error {
	job, err := s.job(i, h)
	if err != nil {
		return fmt.Errorf("Harness %s: %w", h.Agent.Name(), err)
	}
	c, err := h.Agent.Configure(job)
	if err != nil {
		return fmt.Errorf("Harness %s: %w", h.Agent.Name(), err)
	}
	if err := checkPlaceholder(c); err != nil {
		return fmt.Errorf("Harness %s: %w", h.Agent.Name(), err)
	}
	made := map[string]bool{job.Home: true}
	// Folders the harness keeps its state in belong to its user.
	var folder func(string)
	folder = func(dir string) {
		if made[dir] || !inside(dir, job.Home) {
			return
		}
		folder(path.Dir(dir))
		made[dir] = true
		add(wire.Step{Label: "directory " + dir, File: &wire.File{Path: dir, Dir: true, Owner: h.User, Group: h.User, Mode: 0o755}})
	}
	for _, f := range c.Files {
		folder(path.Dir(f.Path))
		st := file(f.Path, string(f.Data))
		if f.Owned {
			st.File.Owner, st.File.Group = h.User, h.User
		}
		add(st)
	}
	to, rules, err := h.access(h.Rules)
	if err != nil {
		return fmt.Errorf("Harness %s: %w", h.Agent.Name(), err)
	}
	p.Proxies = append(p.Proxies, wire.Proxy{
		Name: h.Agent.Name(), Port: proxyPort + i, Upstream: cmpOr(h.Upstream, to.Upstream), Rules: rules,
		Header: to.Header, Prefix: to.Prefix, Requests: requests(h.MaxRequests), Models: append([]string{to.Model}, h.OtherModels...),
	})
	return nil
}

func requests(limit int) int {
	if limit == 0 {
		return DefaultMaxRequests
	}
	return limit
}

// checkPlaceholder makes sure that a harness gets its token, and in a place
// that other users cannot read.
func checkPlaceholder(c harness.Config) error {
	has := func(s string) bool { return strings.Contains(s, harness.Placeholder) }
	if slices.ContainsFunc(c.Args, has) || slices.ContainsFunc(c.Files, func(f harness.File) bool { return has(string(f.Data)) }) {
		return errors.New("harness.Placeholder belongs in Env, because others can read arguments and files")
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(c.Env)), has) {
		return errors.New("Env needs harness.Placeholder in place of the key")
	}
	return nil
}

// access combines what a harness needs with more rules, and refuses rules
// that would leave it without a model.
func (h Harness) access(more []ProxyRule) (harness.Provider, []wire.Rule, error) {
	to, err := h.Agent.Provider(h.Model)
	if err != nil {
		return to, nil, err
	}
	if len(to.Requests) == 0 {
		return to, nil, errors.New("its Provider lists no Requests")
	}
	var rules []ProxyRule
	for _, r := range to.Requests {
		rules = append(rules, Allow(r))
	}
	all, err := wireRules(append(rules, more...))
	return to, all, err
}

// check finds mistakes in the rules of a proxy.
func (p Proxy) check(rules []ProxyRule) ([]wire.Rule, error) {
	all, err := wireRules(rules)
	if p.Upstream == "" && slices.ContainsFunc(all, func(r wire.Rule) bool { return !r.Deny && r.Status == 0 }) {
		err = errors.Join(err, errors.New("Allow needs an Upstream to forward to"))
	}
	return all, err
}

func wireRules(rules []ProxyRule) ([]wire.Rule, error) {
	var all []wire.Rule
	var errs []error
	for _, r := range rules {
		w, err := proxy.Parse(r.pattern)
		w.Deny, w.Status, w.Body, w.Delay = r.deny, r.status, r.body, r.delay
		if r.reply && (r.status < 200 || r.status > 599) {
			err = errors.Join(err, fmt.Errorf("Reply %s: %d is not a status from 200 to 599", w.Path, r.status))
		}
		if r.delay < 0 || r.deny && r.delay != 0 {
			err = errors.Join(err, fmt.Errorf("%s: Delay is for Allow and Reply, and not negative", w))
		}
		if r.max != nil {
			w.Requests = *r.max
			if r.deny || *r.max < 1 {
				err = errors.Join(err, fmt.Errorf("%s: Max is for Allow and Reply, and at least 1", w))
			}
		}
		all, errs = append(all, w), append(errs, err)
	}
	return all, errors.Join(errs...)
}

// access is the file with the variables of a user's proxies, if there are any.
func (s *spec) access(user string) []string {
	if slices.ContainsFunc(s.proxies, func(p Proxy) bool { return slices.Contains(p.Users, user) }) {
		return []string{wire.AccessDir + "/" + user + ".env"}
	}
	return nil
}

func (s *spec) addProxies(p *wire.Plan) error {
	for i, x := range s.proxies {
		rules, err := x.check(x.Rules)
		if err != nil {
			return fmt.Errorf("Proxy %s: %w", x.Name, err)
		}
		if x.Header == "" {
			x.Header, x.Prefix = "Authorization", "Bearer "
		}
		p.Proxies = append(p.Proxies, wire.Proxy{
			Name: x.Name, Port: proxyPort + len(s.harnesses) + i, Upstream: x.Upstream, Rules: rules,
			Header: x.Header, Prefix: x.Prefix, Requests: requests(x.MaxRequests), Users: x.Users,
		})
	}
	return nil
}

// checks lists what must be true once the sandbox has started.
func (s *spec) checks(p *wire.Plan) []wire.Check {
	var list []wire.Check
	add := func(kind, name string, want map[string]string) {
		list = append(list, wire.Check{Kind: kind, Name: name, Want: want})
	}
	for _, a := range s.apt {
		name, version, _ := strings.Cut(a, "=")
		add("package", name, map[string]string{"version": version})
	}
	for _, g := range s.groups {
		add("group", g, nil)
	}
	for _, u := range s.users {
		want := map[string]string{"groups": strings.Join(u.Groups, ",")}
		if u.Home != "" {
			want["home"] = u.Home
		}
		if u.Shell != "" {
			want["shell"] = u.Shell
		}
		add("user", u.Name, want)
	}
	changed := len(s.commands) > 0
	for _, stage := range p.Stages[1:] {
		for _, st := range stage.Steps {
			if f := st.File; f != nil && f.Link == "" {
				c := *f
				if changed && !f.Dir {
					// A setup command may have changed it on purpose.
					c.Data = nil
				}
				list = append(list, wire.Check{Kind: "file", Name: f.Path, File: &c, Want: map[string]string{"content": strconv.FormatBool(!changed && !f.Dir)}})
			}
		}
	}
	for _, v := range s.services {
		state := "active"
		if v.Disabled || slices.ContainsFunc(s.timers, func(t Timer) bool { return t.Name == v.Name }) {
			state = "loaded"
		} else if v.Type == "oneshot" {
			state = "succeeded"
		}
		add("service", v.Name+".service", map[string]string{"state": state, "user": v.User})
	}
	for _, t := range s.timers {
		add("service", t.Name+".timer", map[string]string{"state": "active"})
	}
	for _, r := range s.permissions {
		add("service", unitNames([]string{r.Service}), map[string]string{"state": "loaded"})
	}
	for _, k := range slices.Sorted(maps.Keys(s.sysctls)) {
		add("sysctl", k, map[string]string{"value": s.sysctls[k]})
	}
	return list
}
