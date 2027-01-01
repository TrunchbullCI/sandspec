# Design

A Go library that declares a Linux sandbox and runs agents in it. You say what
the sandbox contains: packages, users, files, systemd services, network rules,
coding agents. The library sets it up as root on a throwaway VM and checks that
it matches. Agents then work in it as ordinary users who cannot become root.

Status: v0. The API can still change.

## A whole sandbox

```go
var Shop = sandbox.New("ubuntu:24.04",
	sandbox.Apt("nginx-light", "python3-venv", "curl"),
	sandbox.Group("deployers"),
	sandbox.User{Name: "shop", System: true, Home: "/srv/shop", Groups: []string{"deployers"}},
	sandbox.User{Name: "ops", Groups: []string{"deployers", "systemd-journal"}, Agent: true},

	sandbox.Pip("fastapi==0.115.0", "uvicorn").Into("/srv/shop/venv").As("shop"),
	sandbox.Dir{Path: "/srv/shop/data", Owner: "shop", Group: "deployers", Mode: 0o2770},
	sandbox.File{Path: "/etc/shop/env", Content: "PORT=8000\n", Group: "shop", Mode: 0o640},
	sandbox.File{Path: "/srv/shop/app.py", Content: app, Owner: "shop", Group: "deployers", Mode: 0o664},

	sandbox.Service{
		Name: "shop", User: "shop", Dir: "/srv/shop",
		Exec:    "/srv/shop/venv/bin/uvicorn app:app --port 8000",
		EnvFile: "/etc/shop/env", After: []string{"network.target"},
		Restart: "on-failure", Limits: sandbox.Limits{Memory: 256 << 20},
	},
	sandbox.Service{Name: "tidy", User: "shop", Exec: "/usr/bin/find /srv/shop/data -mtime +1 -delete", Type: "oneshot", Disabled: true},
	sandbox.Timer{Name: "tidy", Calendar: "hourly"},
	sandbox.Permission{User: "ops", Service: "shop", Actions: []string{"restart"}},
	sandbox.Permission{User: "ops", Service: "nginx", Actions: []string{"start", "restart"}},

	sandbox.Network{
		Open: []int{80}, // ports of the sandbox that you can reach from outside
		Allow: []sandbox.Destination{
			sandbox.Domain("pypi.org", 443), sandbox.Domain("files.pythonhosted.org", 443),
			sandbox.Address("203.0.113.7/32", 5432),
		},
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
packages and `Sudo` from cloud-init; one checked declaration from NixOS.

### Root

Root belongs to setup: the library, acting for whoever wrote the declaration. An
agent never has it and cannot get it.

- An agent's user cannot be root, have `Sudo`, or be in a group that amounts to
  root, such as sudo, docker, disk or shadow. The declaration is refused.
- An agent's processes have no capabilities and no_new_privs, so setuid programs
  such as sudo and su do not work for them, and a system call filter.
- After the build, every root service's program, settings and directories, and
  everything that came with the system, are checked for anything an agent could
  write. One finding stops the run.
- `Permission` grants one action on one service through a polkit rule. Every other
  polkit request from an agent is refused.
- Services with a `User` cannot gain privileges either, so changing their code
  leads no further than that user.

### Order

Items can be written in any order. They are applied in this one: system
packages, groups, users, directories, language packages, harnesses, files, setup
commands, services, timers and permissions. Network and limits are applied from
outside the sandbox when it starts.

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
2. **Build.** The declaration becomes a plan: steps in three stages, for system
   packages, for accounts with their language packages and harnesses, and for
   files, commands and services. Each stage is one filesystem layer, cached by a
   hash of everything before it, so editing a file reinstalls nothing.
3. **Boot.** systemd starts on a clean copy of the layers. This takes about a
   second, and so does going back to the start between attempts.
4. **Verify.** Users, groups, files, packages, services and sysctls are compared
   with the declaration. Any difference is an error that lists all of them.

A declaration is only ever applied to a sandbox. No code path applies one to the
machine the library runs on, and an SSH host must be marked `Throwaway`.

## Harnesses

```go
sandbox.Harness{
	Agent:   harness.ClaudeCode{Version: "2.x.y"}, // or harness.Codex, harness.Pi
	User:    "ops",
	Dir:     "/srv/shop",
	Context: "You are on call for this shop.",  // CLAUDE.md or AGENTS.md
	Model:   "claude-sonnet-5-6", // required, a full name
	Skills:  skills, // an fs.FS of Agent Skills folders
	MCP:     []harness.MCPServer{{Name: "docs", Command: []string{"docs-mcp"}}},
	Tools:   []string{"Bash", "Read", "Edit"},
	MaxTurns: 40,
	Key:     harness.KeyFromEnv("ANTHROPIC_API_KEY"), // read on your side, never sent inside
}
```

The task is not here: it is the `Goal` of the scenario, because the same task goes to
every agent. A harness that runs without a scenario has a `Goal` of its own.

The harness talks to an address on the sandbox's gateway. A proxy there, outside
the sandbox, adds the key and forwards the few requests the harness needs to the
provider. Inside there is only a random token, made for one run and revoked when it
ends. It is in the harness's environment, which other users cannot read, and never on
a command line. A call without it is refused before the provider hears of it, and does
not count towards `MaxRequests`. Output and transcript are captured outside as they
are written.

The proxy also reads which model a request names, and refuses any but `Model` and
`OtherModels`: in the request itself, as a fallback, or in a tool that the provider
runs. So `Model` must be a full name; an alias such as `opus` is refused. Claude Code
uses a second model for small jobs and subagents. It gets `Model` for those too,
unless `OtherModels` has one of that family, such as `claude-haiku-4-5`.

Pi works with many providers, so its `Model` names one: `anthropic/...`,
`openai/...` or `openrouter/...`. Each has its own address, paths and key header.

| | Claude Code | Codex | Pi |
| --- | --- | --- | --- |
| Context, skills, MCP servers | yes | yes | yes |
| `Tools` | yes | refused | yes, with Pi's names, such as `bash` |
| `MaxTurns` | yes | refused | refused |
| `MaxRequests`, `Timeout` | yes | yes | yes |
| Own estimate of the cost | yes | no | yes |

An option that a harness cannot honour is an error and is never dropped.

## Proxies

`sandbox.Proxy` is the harness's proxy for any other service. The README shows one.
The differences: the author writes the rules, requests are not read, and each user
in `Users` gets a token when the sandbox starts, in variables and in a file of its
own under `/run/proxy`. A reset makes new ones.

Rules have no order, like everything else in a declaration, so that a `Deny` cannot be
defeated by a line above it. `Deny` ignores case, because some servers do. The path
is sent on in exactly the form that was checked, and headers that make some servers
read another method or path are removed.

A third kind of rule, `Reply`, answers by itself, with an optional delay. The helper
does this, so nothing of the author's runs on the VM and it needs no connection to
the author's program. A `Reply` with a `Max` steps aside when it is used up, so a failure
can end without an event. Replies do not count towards `MaxRequests` and are marked in
the connection log, which a grader can use to see what a program really sent.

A harness starts with rules for the requests it needs, and `Harness.Rules` adds to
them. A `Deny` that would leave it without a model is a mistake that `check` reports.
A scenario may still do that during a run, with `sim.ChangeProxy`.

`Cut` ends what `Network` allows. It leaves proxies alone, so a harness keeps its model
while its world is offline.

## Network

There is one `Network` declaration. The sandbox's only interface leads to a
network stack inside the helper, in user space. No packet is routed by the host's
kernel, so nothing depends on which netfilter modules the kernel has. The stack
sees every attempt and decides:

- Everything is refused unless `Allow` has it.
- The only DNS server is the helper's. Allowed names get a stand-in address;
  other names get no answer. Queries never leave the host, so they carry nothing
  out. Other DNS servers are ordinary refused destinations.
- An allowed name is resolved by the helper when a connection is made, and must
  lead to a public address.
- Link-local addresses are refused whatever `Allow` says, because that is where cloud
  VMs get their secrets.
- Every attempt is logged with its time, protocol, destination and verdict,
  IPv6 and non-TCP included.
- The rules can be replaced or everything cut during a run.

The rules apply to the whole sandbox, not to single users. A `Run` step can still
add iptables rules inside, for example between services.

## Where it runs

```mermaid
flowchart LR
  you["Your program or CLI"] -- "ssh, stdio" --> helper
  subgraph vm["Throwaway VM with an expiry"]
    helper["simbox helper: network, proxies with keys, limits, logs"]
    subgraph box["Sandbox: the declared root filesystem"]
      systemd["systemd"] --> services
      agent["agent, ordinary user"]
    end
    helper --> box
  end
```

The host is a throwaway VM: a Fly Machine by default, a VM on AWS or Google Cloud, any
SSH host with root, or Lima on a Mac. It holds one sandbox at a time, and the VM is what separates the
sandbox from everything else.

The sandbox is a clean root filesystem on that VM rather than the VM's own root,
for three reasons. Fly runs its own program as PID 1, so systemd needs its own
PID namespace there anyway. Going back to the start takes a second instead of a
reinstall. And the helper, keys, answers and grader are not in the agent's
filesystem at all, so no file mode has to protect them. There is no user
namespace and no second layer of virtualization: setup is real root.

```go
func main() { cli.Main(Shop) }
```

```text
go run . check                 find mistakes without running anything
go run . up --ttl 1h           build, boot and verify on a remote host
go run . run --as ops -- cmd   run a command, or the declared harness with no command
go run . logs -f               follow output, or --network for the connection log
go run . fetch /srv/shop out/  copy files out
go run . open 80               open a port of the sandbox on your computer
go run . reset                 go back to a clean copy
go run . sim keep-it-up        play a scenario on a host of its own
go run . compare keep-it-up    play it with several agents, each attempt on a new VM
go run . down                  destroy the host
simbox list | down --all       only what this tool created
```

When its time is up a sandbox ends, whether or not anyone is connected. A Fly, AWS or
Google Cloud VM goes with it; a Lima or SSH one stays.

## Simulations

A simulation puts participants, time and a grader on top of a sandbox.

### Turn-based

The agent runs a command, then the world responds.

```go
var FixTheShop = sim.Scenario{
	Name:    "fix-the-shop",
	Sandbox: Shop,
	Mode:    sim.TurnBased{MaxSteps: 15, ActionTimeout: 2 * time.Minute},
	Goal:    "The shop does not answer on port 80. Fix it, and keep it fixed.",
	Participants: []sim.Participant{{
		Name: "operator", User: "ops",
		Agent: sim.Model{BaseURL: "https://api.example.com/v1", Name: "some-model", KeyEnv: "API_KEY"},
	}},
	Events: []sim.Happening{
		// Without a turn these happen before the first one. The agent has a
		// way to fix each: it can write in /srv/shop and may restart the service.
		{Name: "a bad edit", Do: sim.Exec("sed -i ... /srv/shop/app.py && systemctl restart shop")},
		{Name: "a lost menu", Do: sim.Exec("rm /srv/shop/data/menu.json")}, // a backup is next to it
		{Name: "a crash", Turn: 3, Do: sim.KillService("shop")},
	},
	Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
		// Places an order from outside and checks its receipt, then restarts
		// the services and does it again.
	},
}
```

### Dynamic

The sandbox keeps running while the agent thinks.

```go
var KeepItUp = sim.Scenario{
	Name:    "keep-it-up",
	Sandbox: Shop,
	Mode:    sim.Dynamic{TickRate: 4, Duration: 40 * time.Second},
	Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: agent}},
	Events: []sim.Happening{
		{Name: "crash", At: 5 * time.Second, Do: sim.KillService("shop")},
		{Name: "disk fills", At: 13 * time.Second, Do: sim.FillDisk("/srv/shop/data/core.dump", 1<<30)},
		{Name: "rush", At: 20 * time.Second, Do: sim.Traffic{Port: 80, Path: "/?order=rush", Requests: 200}.Send},
		{Name: "web server stops", At: 22 * time.Second, When: sim.Passing("site", 3*time.Second), Do: sim.StopService("nginx")},
	},
	// Asked every tick, by the clock of the VM. The limit is on the shop's own time.
	Checks: []sim.Check{{Name: "site", Port: 80, Path: newOrder, Judge: receipt, Limit: 250 * time.Millisecond}},
	Grader: func(_ context.Context, _ *sandbox.Live, r sim.Record) (sim.Grade, error) {
		up := r.Uptime("site")
		return sim.Grade{Pass: up >= 0.7, Score: up}, nil
	},
}
```

Everything that breaks can be repaired as `ops`: it may restart `shop` and
`nginx`, and it owns enough of `/srv/shop/data` to delete the file that fills the
disk. A test solves every demo as the agent's own user, so none asks for more
than the declaration grants.

A check measures the sandbox and not the connection to it. With `WallClock` the helper on
the VM makes every request when it is due, times it, and keeps the answer until the
connection takes it:

- A slow or stalled connection delays answers and changes none. After play the attempt
  waits up to 30 seconds for the rest.
- No answer within `Limit`, a refused connection, and a VM too busy to ask on time all
  count as failed. An agent cannot gain by keeping its own VM busy.
- Only an answer that the helper has and the connection never brought is left out. If that
  is more than 5% of a check's samples the attempt is broken, not failed: the uptime could
  be off by more than that. An agent whose pages are big enough to fill a slow connection
  can break its attempt this way, but a broken attempt has no grade.
- `Passing` looks at these answers too. A stalled connection can make such an event late,
  because no event can reach the sandbox while it stands still.

With `WallClock` thinking costs time. With `Stepped` the whole sandbox is frozen while
an agent thinks. Kernel clocks keep counting while it is frozen, so a timer may
fire early after a long thought.

The grader runs in your program, after the agent is stopped. It looks at files,
services and ports as root, through the same connection.

### Comparing agents

A participant is a seat with a user. Its `Agent` is the default, and
`Scenario.With` gives the seat to a `Contender`: a harness with a model, a `sim.Model`, or
a script. `Scenario.Compare` does that for several of them.

- The declared harness is a template. Its folder, context, skills, MCP servers and
  limits pass to the contender. Its key, address and other models pass only to the same
  provider, so a key never reaches a different one. `Tools` and `Rules` that do not fit
  are an error, because a comparison must not lose a limit without a word.
- Only the contender is installed, so a script needs no key.
- Every attempt gets a new VM. A reset between attempts is clean, but shares a kernel
  and whatever an agent may have done to it. A host that cannot give a new one is refused.
- The results are one folder, described in [RESULTS.md](RESULTS.md). Secrets are removed from
  an attempt before anyone gets it, also from what `Run` and `Compare` return.
- The fingerprint in it covers the program's source, `go.mod`, `go.sum` and the lock file. When
  the running program may not be that source there is none, because a wrong one would make
  different scenarios look the same.
- A `View` is filmed by a Chrome on the computer that runs the library, for every host. On the VM it
  would take memory and processor time from the sandbox, and tens of seconds to install each time.
  It reaches the page as `Live.Dial` does. It is controlled through pipes that no page can reach, and
  its only way out is a proxy in this program that lets one address through. Each browser has to hold
  against a hostile page before it films.
- Attempt n has the same seed for everyone, and everyone's first attempt goes before
  anyone's second, so a run that was stopped is still a fair one.
- An attempt that broke has an error and no grade. It counts for nobody.

A Lima VM takes too long to create for this, so each attempt gets a copy of one that is
turned off. Copies share its disk blocks and its cached packages. No agent has root in the VM it
is copied from, but it is not a freshly installed one.

## Isolation

An agent in the sandbox is an ordinary user without a way up, as described under
Root, in a cgroup of its own that is killed when it is done. The helper reads
its state back from the kernel before the first instruction. A missing
protection stops the run with its name and the reason.

A program that takes part in a simulation without a sandbox gets one of its own:
one unprivileged user, a read-only filesystem and no network.

Landlock and KVM are not needed. Everything shares the VM's kernel. That protects
an evaluation from its own agent. For hostile strangers' code, use a VM per run
and nothing else on it.

## Seams

- `sandbox.Host` is anything that can carry a connection to the helper.
- Several sandboxes on one VM would add a user namespace to each.
- `host.Provider` creates, lists and destroys VMs.
- `harness.Agent` says how to install and start a coding agent.
- Several sandboxes on one private network: each sandbox already ends in a
  user-space network, which could be shared.
