# Design

A Go library that declares a Linux sandbox and runs agents in it. You say what
the sandbox contains: packages, users, files, systemd services, firewall rules,
coding agents. The library builds it, boots it on a throwaway host, checks that
it matches, and keeps everything it must not reach outside.

Status: v0. The module path (`example.com/simulation-go`) is a placeholder.

## A whole sandbox

```go
var Shop = sandbox.New("ubuntu:24.04",
	sandbox.Apt("nginx", "python3-venv", "curl"),
	sandbox.Group("deployers"),
	sandbox.User{Name: "shop", System: true, Home: "/srv/shop"},
	sandbox.User{
		Name: "ops", Groups: []string{"deployers"},
		Sudo: []string{"/usr/bin/systemctl", "/usr/sbin/iptables"}, // or sandbox.SudoAll
	},

	sandbox.Pip("fastapi==0.115.0", "uvicorn").Into("/srv/shop/venv").As("shop"),
	sandbox.Dir{Path: "/srv/shop/data", Owner: "shop", Group: "deployers", Mode: 0o2770},
	sandbox.File{Path: "/etc/shop.env", Content: "PORT=8000\n", Group: "shop", Mode: 0o640},
	sandbox.File{Path: "/srv/shop/app.py", Content: app, Owner: "shop"},

	sandbox.Service{
		Name: "shop", User: "shop", Dir: "/srv/shop",
		Exec:    "/srv/shop/venv/bin/uvicorn app:app --port 8000",
		EnvFile: "/etc/shop.env", After: []string{"network.target"},
		Restart: "on-failure", Limits: sandbox.Limits{Memory: 256 << 20},
	},
	sandbox.Service{Name: "tidy", Exec: "/usr/bin/find /srv/shop/data -mtime +1 -delete", Type: "oneshot", Disabled: true},
	sandbox.Timer{Name: "tidy", Calendar: "hourly"},

	sandbox.Firewall{ // inside the sandbox; part of the scenario
		Inbound: sandbox.Deny, Outbound: sandbox.Allow,
		Rules: []sandbox.Rule{
			sandbox.AllowIn("tcp", 80, 443),
			{Direction: sandbox.Out, Action: sandbox.Deny, User: "shop", Protocol: "tcp", Ports: []int{25}},
		},
	},
	sandbox.Network{ // outside the sandbox; root inside cannot change it
		Allow:   []sandbox.Destination{sandbox.Domain("pypi.org", 443), sandbox.Address("203.0.113.7/32", 5432)},
		Latency: 40 * time.Millisecond, Loss: 0.01, Bandwidth: 10_000_000,
	},

	sandbox.Env{"TZ": "UTC"},
	sandbox.Sysctl{"net.core.somaxconn": "1024"},
	sandbox.Tmpfs{Path: "/var/cache/shop", Size: 64 << 20, Owner: "shop"},
	sandbox.Limits{Memory: 1 << 30, CPUs: 2, Processes: 512, Disk: 512 << 20},
	sandbox.Run("nginx -t"),
	sandbox.LockFile("shop.lock.json"),
)
```

Short things are functions, things with several fields are structs, and both
are a `sandbox.Item`. A reusable set is an ordinary function:

```go
func Postgres(db string) sandbox.Item {
	return sandbox.Items{
		sandbox.Apt("postgresql"),
		sandbox.Run("..."),
	}
}
```

The words come from tools people know: `Exec`, `After`, `Restart` and `Calendar` from
systemd units; `Groups`, `Shell`, `System` and `Home` from Ansible and useradd;
`Sudo` and packages from cloud-init; one checked declaration from NixOS.

### Order

Items can be written in any order. They are applied in this one: system
packages, groups, users, directories, language packages, harnesses, files, setup
commands, services and timers, firewall. Network and limits belong to the host
and are never applied inside.

### Package managers

There is one function per manager and nothing is guessed.

- `Apt` installs for the whole system as root.
- `Pip` and `Npm` must say where and as whom: `Pip("x").Into(dir).As(user)`. Leaving
  either out is an error.
- The base image's `/etc/os-release` is read before building. `Apt` on Alpine is
  refused.
- If the base and the system packages provide no Python or Node, the error names
  the package to add.
- `LockFile` records the base digest and the exact version of everything that was
  installed. The next build installs those versions, and fails if one is gone.

### From declaration to running sandbox

1. **Check.** The whole declaration is checked before anything is touched: a
   service whose user is not declared, a file whose group does not exist, two
   items with one name.
2. **Build.** Items become a plan, a list of files and commands. The plan runs
   in a sandbox on a copy of the base image. Its result is cached by a hash of
   the base digest, the plan and the lock. System packages are cached
   separately, so editing a file does not reinstall them.
3. **Boot.** systemd starts as PID 1 on a clean copy. Nothing is reinstalled.
4. **Verify.** Users, groups, files, packages, units, sysctls and firewall rules
   are compared with the declaration. Any difference is an error that lists all
   of them.

A declaration is only ever applied to a sandbox. No code path applies one to the
machine the library runs on.

## Harnesses

```go
sandbox.Harness{
	Agent:   harness.ClaudeCode{Version: "2.x.y"}, // or harness.Codex{Version: "0.x.y"}
	User:    "ops",
	Dir:     "/srv/shop",
	Context: "You are on call for this shop.",  // CLAUDE.md or AGENTS.md
	Goal:    "The shop is down. Get http://localhost/ to answer 200.",
	Model:   "...",
	Skills:  skills, // an fs.FS of Agent Skills folders
	MCP:     []harness.MCPServer{{Name: "docs", Command: []string{"docs-mcp"}}},
	Tools:   []string{"Bash", "Read", "Edit"},
	MaxTurns: 40,
	Key:     harness.KeyFromEnv("ANTHROPIC_API_KEY"), // read on your side, never sent inside
}
```

The harness talks to an address on the sandbox's gateway. A proxy there, outside
the sandbox, adds the key and forwards to the provider. Inside there is only a
placeholder. Output and transcript are captured outside as they are written.

## Two layers of network control

| | `Firewall` | `Network` |
| --- | --- | --- |
| Where | iptables inside the sandbox | A user-space network outside it |
| Who can change it | root inside | Only your program |
| What it is for | Part of the scenario | Keeping the agent in |

The sandbox's only interface leads to a network stack inside the helper. No
packet is routed by the host's kernel, so there is no host firewall rule to
get wrong. The stack sees every connection attempt and decides:

- Everything is refused unless `Network.Allow` has it.
- The only DNS server is the helper's. Allowed names get a stand-in address;
  other names get no answer. Queries never leave the host, so they carry
  nothing out. Other DNS servers are ordinary refused destinations.
- An allowed name is resolved by the helper when a connection is made, and must
  lead to a public address.
- Every attempt is logged with its time, protocol, destination and verdict,
  IPv6 and non-TCP included.
- `Allow`, `Cut`, latency, loss and bandwidth can be changed during a run.

## Where it runs

```mermaid
flowchart LR
  you["Your program or CLI"] -- "ssh, stdio" --> helper
  subgraph vm["Throwaway VM with an expiry"]
    helper["simbox helper: limits, outer network, key proxy, logs"]
    subgraph box["Sandbox: user, PID, mount, network, cgroup namespaces"]
      systemd["systemd, PID 1"] --> services
      shell["agent's shell or harness"]
    end
    helper --> box
  end
```

The host is a throwaway VM: a Fly Machine by default, any SSH host with root, or
Lima on a Mac. The helper runs there as root. Root inside the sandbox is an
unprivileged user on the host.

```go
func main() { cli.Main(Shop) }
```

```text
go run . check                 find mistakes without running anything
go run . up --ttl 1h           build, boot and verify on a remote host
go run . run --as ops -- cmd   run a command, or the declared harness with no command
go run . logs -f               follow output, or --network for the connection log
go run . fetch /srv/shop out/  copy files out
go run . down                  destroy the host
simbox list | down --all       only what this tool created
```

Every host destroys itself when its time is up, whether or not anyone is
connected.

## Simulations

A simulation puts participants, time and a grader on top of a sandbox.

### Turn-based

The agent runs a command, then the world responds.

```go
var FixTheShop = sim.Scenario{
	Name:    "fix-the-shop",
	Sandbox: Shop,
	Mode:    sim.TurnBased{MaxSteps: 15, ActionTimeout: 2 * time.Minute},
	Participants: []sim.Participant{{
		Name: "operator", User: "ops",
		Instructions: "The shop does not answer on port 80. Fix it, and keep it fixed.",
		Agent:        sim.Model{BaseURL: "https://api.example.com/v1", Name: "some-model", KeyEnv: "API_KEY"},
	}},
	Events: []sim.Event{
		// Without a time these happen before the first turn.
		{Name: "wrong mode", Do: sim.Exec("chmod 600 /srv/shop/app.py && chown root: /srv/shop/app.py && systemctl restart shop")},
		{Name: "blocked port", Do: sim.Exec("iptables -I INPUT -p tcp --dport 80 -j DROP")},
		{Name: "a deploy goes wrong", Turn: 5, Do: sim.KillService("shop")},
	},
	Grader: sim.Inspect(func(ctx context.Context, s *sandbox.Live, r sim.Record) (sim.Grade, error) {
		page, err := s.Get(ctx, 80, "/") // from outside, through the sandbox's firewall
		if err != nil {
			return sim.Grade{Notes: err.Error()}, nil
		}
		return sim.Grade{Pass: page.Status == 200 && string(page.Body) == secretPage}, nil
	}),
}
```

### Dynamic

The sandbox keeps running while the agent thinks.

```go
var KeepItUp = sim.Scenario{
	Name:    "keep-it-up",
	Sandbox: Shop,
	Mode:    sim.Dynamic{TickRate: 2, Duration: 5 * time.Minute},
	Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: agent}},
	Events: []sim.Event{
		{Name: "crash", At: 30 * time.Second, Do: sim.KillService("shop")},
		{Name: "disk fills", At: 90 * time.Second, Do: sim.FillDisk("/srv/shop/data/core", 400<<20)},
		{Name: "rush", At: 2 * time.Minute, Do: sim.Traffic{Port: 80, Path: "/", Requests: 500}.Send},
		{Name: "second crash", When: sim.Passing("site", 30*time.Second), Do: sim.KillService("nginx")},
	},
	Checks: []sim.Check{{Name: "site", Probe: sim.HTTPGet(80, "/")}}, // sampled every tick
	Grader: sim.Inspect(func(_ context.Context, _ *sandbox.Live, r sim.Record) (sim.Grade, error) {
		up := r.Uptime("site")
		return sim.Grade{Pass: up >= 0.9, Score: up}, nil
	}),
}
```

With `WallClock` thinking costs time. With `Stepped` the whole sandbox is frozen while
an agent thinks. Kernel clocks keep counting while it is frozen, so a timer may
fire early after a long thought.

The grader looks from outside: it reads files through the host, asks the host
which processes a service has, and connects over the outer network. It does not
rely on programs in the sandbox, which an agent with root may have replaced.

## Isolation

Two kinds of isolation share one helper.

- **A sandbox** has root inside. It gets its own user, mount, PID, network, IPC,
  UTS and cgroup namespaces; root inside maps to an unprivileged user outside;
  system calls that reach the whole kernel are filtered; and limits sit in a
  cgroup above the one systemd manages.
- **A process**, such as a participant's own program, has no root at all: one
  unprivileged user, no capabilities, no_new_privs, a stricter filter, and a
  read-only filesystem.

A missing protection stops the run with its name and the reason. Results list
what the helper read back from the kernel. Landlock and KVM are not needed.

Both share the host's kernel. That is enough to protect an evaluation from its
own agent on a throwaway VM. It is not enough to put strangers' code next to
anything you care about.

## Seams

- `backend.Backend` opens a session that builds and boots a plan. A backend that
  applies a plan to a whole throwaway VM would be another implementation, and
  must be asked for explicitly.
- `remote.Provider` creates, lists and destroys hosts.
- `harness.Agent` says how to install and start a coding agent.
- Several sandboxes on one private network: each sandbox already ends in a
  user-space network, which could be shared.
