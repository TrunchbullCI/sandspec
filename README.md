# sandspec

A Go library that declares a Linux sandbox and runs agents in it.

You declare packages, users, files, systemd services, network rules and coding
agents. The library sets the sandbox up as root on a throwaway VM and checks that
the result matches. Agents work in it as ordinary users and cannot become root.
On top of that you can play scenarios, turn by turn or while the clock runs, and
grade them.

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

```sh
go run . check                                # find mistakes without running anything
go run . up --ttl 1h                          # on a new Fly Machine, one to two minutes
go run . run --as ops -- curl -s localhost
go run . open 80                              # look at the page in your browser
go run . logs --network                       # everything it tried to reach
go run . down
```

- [examples/shop](examples/shop/main.go) is a full example with two scenarios.
- [examples/pi](examples/pi/main.go) is a test environment for the coding agent
  Pi. Claude Code and Codex are declared the same way.
- [examples/payments](examples/payments/main.go) has a made-up payment service that
  fails for a while and recovers.
- [DESIGN.md](DESIGN.md) explains the API and why it is built this way.
- [HOSTING.md](HOSTING.md) compares hosts, and says what AWS and Google Cloud need
  and cost.
- [skills/linux-sandbox](skills/linux-sandbox/SKILL.md) is a skill that lets a
  coding agent write and run declarations.

To use it in a module of your own, let Go fetch the private repository with your
GitHub access (run `gh auth setup-git` once, or use an SSH `insteadOf` rule), then:

```sh
export GOPRIVATE=github.com/TrunchbullCI/sandspec
go get github.com/TrunchbullCI/sandspec@main
go get -tool github.com/TrunchbullCI/sandspec/cmd/simbox@main    # the helper for the VM is compiled from it
```

## Hosts

| `--host` | What it is | Needs |
| --- | --- | --- |
| `fly` (default) | A new Fly Machine that destroys itself after `--ttl` | the `fly` command, signed in |
| `aws` | A new EC2 instance that terminates itself after `--ttl`. **Not yet run on AWS** | the `aws` command with credentials, a default VPC |
| `gcp` | A new Compute Engine VM that Google Cloud deletes after `--ttl`. **Not yet run on Google Cloud** | the `gcloud` command, signed in, a project with a default network |
| `ssh:user@host` | A throwaway VM of yours. Setup runs as root there | `--throwaway`, and root or passwordless sudo |
| `lima` | A VM on a Mac, for development | `make lima` |

The Go toolchain has to be installed where you run the commands, because the
helper for the VM is compiled from this module.

A declaration is never applied to the machine you run the commands on. `simbox
list` and `simbox down --all` (`go tool simbox`)
touch only what this tool created.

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

The programs in the sandbox and the `fly`, `aws`, `gcloud`, `ssh` and `limactl` commands
are used as they are, so there is no cloud SDK and this tool never handles cloud
credentials. There is no Docker and no containerd.
