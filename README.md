# sandspec

Declare a Linux sandbox in Go, run coding agents in it, and grade what they did.

You list packages, users, files, systemd services, network rules and agents. sandspec
sets all of it up on a throwaway VM and checks that the result matches. Agents such
as Claude Code, Codex and Pi work in it as ordinary users: they cannot become root,
reach only what you allow, and never see your API key. A scenario can break things
while they work, and your own Go code decides whether they passed.

**Status: early.** It is tested on Fly, in Lima and over plain SSH. The code for AWS and
Google Cloud has never run on either. The API can still change between v0 versions.

## What you need

- macOS or Linux with Go. sandspec needs Go 1.27.4; any Go from 1.21 on downloads it by
  itself.
- One place to run sandboxes: a [Fly](https://fly.io) account (about $0.02 an hour), a
  Linux VM that you can throw away, or [Lima](https://lima-vm.io) on a Mac (free).
  [Hosts](#hosts) compares them.
- An API key only when you run an agent with a real model. Everything below works
  without one.

## Quick start

Save this as `main.go` in an empty folder:

```go
package main

import (
	"github.com/TrunchbullCI/sandspec/cli"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

var Web = sandbox.New("ubuntu:24.04",
	sandbox.Name("web"),
	sandbox.Apt("nginx-light", "curl"),
	sandbox.Group("editors"),
	sandbox.User{Name: "ops", Groups: []string{"editors"}, Agent: true},
	sandbox.File{Path: "/var/www/html/index.html", Content: "hello\n", Group: "editors", Mode: 0o664},
	sandbox.Permission{User: "ops", Service: "nginx", Actions: []string{"restart"}},
	sandbox.Network{Open: []int{80}, Allow: []sandbox.Destination{
		sandbox.Domain("pypi.org", 443), sandbox.Domain("files.pythonhosted.org", 443),
	}},
	sandbox.LockFile("web.lock.json"),
)

func main() { cli.Main(Web) }
```

Make it a module. The second line also adds the helper program that sandspec compiles
and copies to the VM:

```sh
go mod init web
go get -tool github.com/TrunchbullCI/sandspec/cmd/simbox@latest
go mod tidy
go run . check                                # find mistakes without running anything
```

Then start it. This uses Fly, so [install its command](https://fly.io/docs/flyctl/install)
and sign in with `fly auth login` first. For another host add `--host` to each command,
or set `SIMBOX_HOST` once.

```sh
go run . up --ttl 1h                          # on a new Fly Machine, one to two minutes
go run . run --as ops -- curl -s localhost    # prints hello
go run . run --as ops -- curl -sS https://example.com    # refused: not in Allow
go run . logs --network                       # everything it tried to reach
go run . open 80                              # look at the page in your browser, until Ctrl-C
go run . down                                 # removes the Machine
```

An hour of this costs about $0.02. If you forget `down`, the Machine destroys itself
after `--ttl`.

### A scenario, without paying for a model

In [this example](skills/linux-sandbox/example/main.go) Claude Code has to repair a web
server. `--try` runs a script in its place, with the same access and the same grader:

```sh
git clone https://github.com/TrunchbullCI/sandspec && cd sandspec
export ANTHROPIC_API_KEY=unused               # nothing is sent with --try
go run ./skills/linux-sandbox/example sim fix-nginx --try \
  "sed 's/listen 80$/listen 80;/' /srv/web/nginx.conf > /tmp/new && cat /tmp/new > /srv/web/nginx.conf; systemctl restart web"
```

It gets a Fly Machine of its own, ends with `fix-nginx: 1 of 1 passed` and removes the
Machine. With `--try true`, which does nothing, it fails. With a real key and without
`--try`, Claude Code does the work and the provider charges you. The one run measured so
far took 5 requests and cost about $0.07.

### Compare agents

The scenario says what to do, and the agent is chosen when you start it. `compare` plays
one scenario with several agents, several times each, and every attempt gets a new VM
that is removed afterwards:

```sh
go run ./skills/linux-sandbox/example compare fix-nginx --attempts 5 --parallel 3 \
  --agent claude-code=claude-sonnet-5-6 --agent codex=gpt-6.2-sol --agent pi=openrouter/z-ai/glm-5
```

Each `--agent` spends money on your key for that provider: `ANTHROPIC_API_KEY`,
`OPENAI_API_KEY` or `OPENROUTER_API_KEY`. Scripts are free and need no key, so try the
grader with them first:

```sh
go run ./skills/linux-sandbox/example compare fix-nginx --attempts 2 --parallel 2 \
  --try nothing=true --try repair="sed 's/listen 80$/listen 80;/' /srv/web/nginx.conf > /tmp/new && cat /tmp/new > /srv/web/nginx.conf; systemctl restart web"
```

It ends with one line for each agent:

```text
AGENT    PASSED  MEAN SCORE  MEAN TIME  REQUESTS  TOKENS IN  OUT  COST  BROKE
nothing  0 of 2  0.00        1s         -         -          -    -     0
repair   2 of 2  1.00        1.1s       -         -          -    -     0
```

- An attempt counts under BROKE, and not in the averages, when the machine, an event or
  the grader failed. That says nothing about the agent.
- A cost is the agent's own estimate, and `unknown` when it gives none, as Codex does.
- The new agent takes over the user, folder, context, skills, MCP servers and limits of
  the harness that the sandbox declares. A limit that does not fit it is an error.
- `--agent claude-code` without a model takes the harness as it is declared.
- `compare` works on `fly`, `aws`, `gcp` and `lima`. An SSH host is one machine, so it
  is refused. On Lima every attempt gets a copy of the `simbox` VM, which has to be
  free for that and is turned off.

In Go this is `Scenario.Compare`, which also takes a `sim.Model` or an agent of yours.

Everything about the comparison is written to a new folder, `--out DIR` or one named after
the scenario and the time: grades, times, transcripts, connections, and a fingerprint of the
source, so that you compare only results of the same scenario. [RESULTS.md](RESULTS.md)
describes the files. API keys and the tokens made for a run are removed from all of them. Mark
any other secret that you put in the sandbox with `sandbox.Secret(value)`. A secret that an
agent has changed, for example by encoding it, is not found.

### Film a page

A scenario can name web pages in the sandbox to film, so that people who look at the results
see what happened. It is optional, and the grader does not see the pictures:

```go
Views: []sim.View{{Name: "shop", Address: "http://localhost/"}},
```

The port has to be in `Network.Open`. A picture is saved when the page looks different than
a second before, up to 200 pictures or 10 MB for each attempt. `compare` puts them in the
results, and `sim` next to its logs.

> **This opens a page that an agent made in a browser on the computer that runs sandspec.**
> Without a view no browser starts. `--no-views` on `sim` and `compare` turns filming off
> without a change to the scenario, for example when somebody else wrote it.

It uses the Google Chrome or Chromium that is installed, or the one that `SIMBOX_CHROME` names.
sandspec does not download one. The page is treated as hostile:

- Every attempt gets a new browser with an empty profile, which is deleted afterwards. If the
  program is killed, the browser ends but the profile stays in the temporary folder. It does
  not get your environment, so it has no API keys, and Chrome's own sandbox stays on.
- It can reach only the address of the view. Everything else is refused, also after redirects
  and for WebSockets, WebRTC and pop-ups. It cannot open local files or save downloads.
- **This is tested before each attempt is filmed,** with a page that tries all of it in that
  very browser. If anything gets out, or Chrome's sandbox is off, that attempt is not filmed.
  The results say why, and the attempt goes on as usual.

What remains:

- A mistake in Chrome that lets a page out of Chrome's own sandbox. Keep Chrome up to date, and
  use `--no-views` if that is too much to risk.
- **Filming makes real requests.** It loads the page about once a second, with everything on it. A
  site that counts visits, limits requests, writes when a page is loaded or is graded from its
  access log can come out different when it is filmed. Use `--no-views` for such a scenario, or
  give it no view.
- A page can keep one processor core of this computer busy for as long as the attempt lasts.
- An agent can see requests in its web server's log, and could show the camera something else
  than it shows the grader. A picture proves nothing, so grade with a `Grader`.
- Secrets that a page shows are in the picture. sandspec cannot remove them.
- With the `Stepped` clock nothing is filmed, because the sandbox is paused while agents think.

### More

- [examples/shop](examples/shop/main.go) is a full example with two scenarios.
- [examples/pi](examples/pi/main.go) is a test environment for the coding agent
  Pi. Claude Code and Codex are declared the same way.
- [examples/payments](examples/payments/main.go) has a made-up payment service that
  fails for a while and recovers.
- [DESIGN.md](DESIGN.md) explains the API and why it is built this way.
- [HOSTING.md](HOSTING.md) compares hosts, and says what AWS and Google Cloud need.
- [skills/linux-sandbox](skills/linux-sandbox/SKILL.md) is a skill that lets a
  coding agent write and run declarations.

## Hosts

| `--host` | What it is | Tested | Cost | Needs |
| --- | --- | --- | --- | --- |
| `fly` (default) | A new Fly Machine that destroys itself after `--ttl` | **yes** | about $0.02 an hour | the `fly` command, signed in |
| `lima` | A VM on a Mac | **yes** | free; 3 GB of memory, up to 12 GB of disk | see below |
| `ssh:user@host` | A Linux VM of yours that you can throw away | **yes** | whatever yours costs | see below |
| `aws` | A new EC2 instance that terminates itself after `--ttl` | **no, never run on AWS** | about $0.05 an hour | the `aws` command with credentials, a default VPC |
| `gcp` | A new Compute Engine VM that Google Cloud deletes after `--ttl` | **no, never run on Google Cloud** | about $0.04 an hour | the `gcloud` command, signed in, a project with the default network |

Prices are for the default size in December 2026, without outgoing traffic. The AWS and
Google Cloud code is tested against stand-ins for those services only; expect small
faults. Models are charged by their provider and are not included.

**Lima.** Install it with `brew install lima` and create the VM once, from the folder of
your module. The first start downloads Ubuntu.

```sh
limactl create --tty=false --name=simbox "$(go list -m -f '{{.Dir}}' github.com/TrunchbullCI/sandspec)/lima/simbox.yaml"
go run . up --host lima
```

`limactl stop simbox` frees the memory and `limactl delete simbox` the disk.

**SSH.** Setup runs as root on that machine, so every command needs `--throwaway` or
`SIMBOX_THROWAWAY=1`. The user must be root or have sudo without a password. Connect
once with `ssh user@host` first: sandspec never asks for a password or accepts an
unknown host key. Ubuntu 24.04 and 26.04 are tested.

With `lima` and `ssh` the end of `--ttl` and `down` remove the sandbox. The VM stays, with
the helper in `/usr/local/bin/simbox` and cached packages in `/var/lib/simbox`.

A declaration is never applied to the machine you run the commands on. `go tool simbox
list` and `go tool simbox down --all` touch only what this tool created. If `compare` was
killed, they show and remove its VMs too. A Lima copy turns itself off after `--ttl`, but its
disk stays until `down --all`.

## Proxies

A `Proxy` lets chosen users call one outside service while the network stays closed.
It runs outside the sandbox and adds the key there.

```go
sandbox.Proxy{
	Name: "github", Upstream: "https://api.github.com", Users: []string{"ops"},
	Key: harness.KeyFromEnv("GITHUB_TOKEN"), // leave it out for a service without one
	Rules: []sandbox.ProxyRule{
		sandbox.Allow("GET /repos/acme/shop/*"),
		sandbox.Allow("POST /repos/acme/shop/issues").Max(5),
		sandbox.Deny("/repos/acme/shop/secrets/*"),
	},
	MaxRequests: 50,
}
```

A request is forwarded if a rule allows it, no rule denies it, and there is room in
the limit of every rule that allows it. The order of rules does not matter.

`sandbox.Reply` answers a request itself, for a service that you make up or for
failures of a real one. This one is busy for four requests and then recovers:

```go
sim.ChangeProxy("payments",
	sandbox.Reply("POST /charges/*", 503, `{"error":"busy"}`).Max(4).Delay(time.Second),
	sandbox.Reply("POST /charges/*", 201, `{"status":"paid"}`), // or Allow, for a real service
)
```

`Deny` goes before `Reply`, and `Reply` before `Allow`. Of several `Reply` rules the first
one answers. `Delay` works on `Allow` too. A proxy whose rules answer everything needs
no `Upstream`. [examples/payments](examples/payments/main.go) is a scenario with this.

- Commands that run as `ops`, and services with `User: "ops"`, have `GITHUB_URL` and
  `GITHUB_TOKEN`. The same variables are in `/run/proxy/ops.env`, which only `ops`
  can read. The token is made for that user and works only here:
  `curl -H "Authorization: Bearer $GITHUB_TOKEN" "$GITHUB_URL/repos/acme/shop/pulls"`.
- Rules see the method and the path, not the query or the body. A path that servers
  could read in two ways is refused: `..`, `//`, or an encoded `/`, `\`, `;` or `%`.
  APIs that need `%2F` in a path do not work.
- WebSockets are not forwarded, and redirects go back to the caller.
- `Live.SetProxyRules` and `sim.ChangeProxy` replace the rules during a run. `Cut` and
  `SetNetwork` do not touch proxies.
- A harness has such a proxy for its model. `Harness.Rules` can make it stricter.
- `logs --network` shows each request, who made it and the rule that decided.

## Threat model

What it protects: an evaluation from the agent it evaluates. The agent

- is an ordinary user with no capabilities, no_new_privs and a system call
  filter. A declaration that would give it root is refused, and so is a root
  service whose program or settings it could write;
- cannot see the helper, API keys, answers or the grader, which are outside its
  filesystem and process namespace;
- reaches only what `Network` and `Proxy` declare. Its only link leads to a network
  stack in the helper, which also answers DNS and logs every attempt;
- can use the harness's API key only through the proxy, while the harness runs, for
  the declared `Model` and `OtherModels`. Other users and services cannot use it, and
  nobody can before or after the run;
- is held to limits on memory, CPU, processes and disk, and is killed with
  everything it started.

Each of these is read back from the kernel before the agent starts. If one is
missing, the run stops and says which.

What it does not protect against:

- **A kernel exploit.** The sandbox shares the VM's kernel. For hostile strangers'
  code, use one VM per run and put nothing else on it.
- **Data leaving through an allowed destination.** An allowed domain gets whatever
  the agent sends it.
- **Files and secrets you declare inside.** An agent that may change a service's
  code can read whatever that service can read.
- **Extra model calls during a run.** The harness's shell commands run as the same
  user, so an agent can read the token of its own run and make calls itself. They
  count like any other: `MaxRequests`, `Timeout` and the declared models limit them.
- **Whoever takes over a user of a `Proxy`.** An agent that can change a service's
  code can use that service's proxies.
- **Prompts and code sent to a model provider.** A harness sends what it reads.
- **This computer from a page that is filmed,** beyond what Chrome's own sandbox and the
  limits in [Film a page](#film-a-page) stop. Only scenarios with `Views` open one.
- **The person who declares.** `Run`, events and graders run as root in the
  sandbox, and graders run in your own program.

## Tests

```sh
make check test                                         # anywhere
make test-lima                                          # attacks on single processes, in Lima
SIMBOX_TEST_HOST=lima go test ./e2e ./examples/... ./skills/... -p 1    # whole sandboxes
SIMBOX_TEST_HOST=ssh:root@host go test ./e2e ./examples/... ./skills/... -p 1
```

The harness tests run the real Claude Code, Codex and Pi programs against a
scripted API and cost nothing. The host must reach the machine that runs the
tests; set `SIMBOX_TEST_STUB` to its address.

## Dependencies

| Module | Why |
| --- | --- |
| gvisor.dev/gvisor | The user-space TCP/IP stack that network control is built on. Only its network packages are used |
| github.com/google/go-containerregistry | Pulls base images by digest without a container runtime |
| github.com/containerd/cgroups/v3 | Creates and reads resource limits, on cgroup v1 and v2 |
| github.com/elastic/go-seccomp-bpf | Compiles the system call filter without cgo |
| github.com/moby/profiles/seccomp, github.com/opencontainers/runtime-spec | Docker's maintained list of safe system calls, and its types |
| github.com/vishvananda/netlink, netns | Creates the sandbox's network link |
| github.com/google/jsonschema-go | Describes actions to a model |
| golang.org/x/sys, golang.org/x/net | Linux system calls, and DNS messages |

Filming a page needs Google Chrome or Chromium, and nothing else does. It is controlled directly,
without a module for it.

The programs in the sandbox and the `fly`, `aws`, `gcloud`, `ssh` and `limactl` commands
are used as they are, so there is no cloud SDK and this tool never handles cloud
credentials. There is no Docker and no containerd.

## License

[MIT](LICENSE). The modules above keep their own licenses, which are Apache 2.0, MIT and
BSD. The coding agents and packages that you install in a sandbox have theirs.

To report a security problem, use "Report a vulnerability" on the repository's Security
page instead of an issue.
