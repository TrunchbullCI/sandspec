---
name: linux-sandbox
description: Declares a Linux sandbox in Go (packages, users, files, systemd services, network rules, coding agents such as Claude Code, Codex or Pi), runs it on a throwaway remote VM, and reports results and cost. Use when asked for a disposable server or test environment, to break something for an agent to fix, to evaluate an agent on a real Linux system, or to control what a sandboxed program can reach.
---

# Linux sandbox

Turn a request such as "a server with a broken nginx that Claude Code has to fix" into
a Go declaration, check it, run it remotely, and report what happened and what it
cost.

## Rules

1. **Ask before spending more than $0.25 in total on machines.** A default Fly
   Machine costs about $0.02 an hour, so one sandbox for an hour or two needs no
   question. State the size, time and estimate when you do ask.
2. **Always ask before a real model run.** `run` without a command, `sim` with
   a harness or a `Model`, and `compare --agent` spend money on the user's API key. Say which model, how
   many attempts and what limits it, and give an estimate. A yes covers what you
   described and nothing more.
3. **Never apply setup to the user's own machine.** Use `--host fly`, or `--host
   lima` on a Mac if they prefer local. Use `--host aws` or `--host gcp` only when the
   user asked for that cloud: it bills their account, about $0.05 an hour. Use `--host ssh:... --throwaway` only when
   the user said that this machine can be thrown away.
4. **Always give a `--ttl` that fits, and run `down` when you are done**, unless the
   user wants to keep it. Then say when it expires.
5. **Never write an API key** into code, a file or a command. Declare
   `harness.KeyFromEnv("NAME")` and ask the user to set the variable.
6. The agent in the sandbox never gets root. Do not work around a refusal; give
   it file access through a group and `Permission` for single service actions.

## Steps

### 1. Set up a module

Needs Go 1.27.4 or newer (older ones from 1.21 download it), and for Fly the `fly` command, signed in (`fly auth
whoami`). Start from the example that comes with the library.

```sh
mkdir my-sandbox && cd my-sandbox && go mod init my-sandbox
go get -tool github.com/TrunchbullCI/sandspec/cmd/simbox@latest
cat "$(go list -m -f '{{.Dir}}' github.com/TrunchbullCI/sandspec)/skills/linux-sandbox/example/main.go" > main.go
go mod tidy
go run . check
```

`-tool` is needed: the helper for the VM is compiled from your module. It
is cached in the user's cache directory, under `simbox`.

### 2. Write the declaration

Change the copy of [example/main.go](example/main.go), a complete sandbox with a
fault, a harness and a grader. For the exact fields run `go doc -all
github.com/TrunchbullCI/sandspec/sandbox` in the module, and `go doc` for
`github.com/TrunchbullCI/sandspec` and `.../harness`. Do not guess names.

Things that go wrong most often:

- **Services that an agent may change need a `User`.** Packaged daemons such as nginx
  start as root, and a root service whose configuration an agent can write is
  refused. Disable the packaged one with `sandbox.Run("systemctl disable nginx")`
  and declare your own `Service` with `User`, and `LowPorts: true` below port 1024.
- **Home directories are private.** If the agent works in another user's home, also
  declare it as a `Dir` with a group they share.
- **Shared files need a group.** Put both users in a `Group`; give the file that
  `Group` and `Mode: 0o664`. An editor that replaces files, such as `sed -i`, also
  needs a writable directory (`0o2775`).
- **The network is closed by default.** `Open` lists ports you can reach from outside;
  `Allow` lists what the sandbox can reach. Package installs during the build are not
  affected, and a harness reaches its provider without being listed. A tool can need
  more names than one: pip needs `pypi.org` and `files.pythonhosted.org`. If the
  user's rule would break something they probably expect to work, tell them.
- **`Run` works while services are not running.** To break something that has to be
  running, use an event in a `Scenario`.
- **`Pip` and `Npm` need `Into(dir)` and `As(user)`**, and their runtime from `Apt`:
  `python3-venv`, or `nodejs` and `npm`.
- **Harness versions must be exact.** Look one up with `npm view @openai/codex
  version`, `npm view @anthropic-ai/claude-code version` or `npm view
  @earendil-works/pi-coding-agent version`.
- **Not every harness has every limit.** `MaxTurns` works for Claude Code only,
  `Tools` for Claude Code and Pi. `MaxRequests` and `Timeout` work for all.
- **Pi's `Model` starts with a provider**: `anthropic/claude-sonnet-5-6`,
  `openai/...` or `openrouter/...`. `Key` has to be a key of that provider. See
  `examples/pi` in the library's folder, which `go list` above prints.
- **`Model` is required**, as a full name and not an alias such as `opus`. Name it in
  the question of step 4. The key works for no other model. If the task needs a
  smaller one for subagents, add it to `OtherModels`.
- **An outside API with a key goes through a `sandbox.Proxy`**, never into a `File` or
  `Env`, and its domain does not belong in `Network.Allow`. Name the `Users` and allow
  only what the task needs, such as `sandbox.Allow("GET /repos/acme/shop/*")`. In the
  sandbox a proxy named `github` is `$GITHUB_URL` with `$GITHUB_TOKEN`; tell the agent
  so in `Context`. To take the service away during a scenario use
  `sim.ChangeProxy("github")`.
- **For an API that does not exist, or one that has to fail, use `sandbox.Reply`** in a
  `Proxy`: a status, a body, and if needed `.Delay(d)` and `.Max(n)`. Switch it with
  `sim.ChangeProxy`. See `examples/payments` in the library's folder.
- **A scheduled job is two items with one name:** a `Timer` and a `Service` with
  `Type: "oneshot"` and `Disabled: true`. A `Permission` to start it lets the agent
  try its repair. Grade by running the job again on new data.

For a task to solve, declare a `sim.Scenario`: `Events` break things, `Participants`
act, `Goal` tells them what to do, `Grader` decides. A harness is `sim.Harness("claude-code")`,
`sim.Harness("codex")` or `sim.Harness("pi")` and takes one turn, so use
`TurnBased{MaxSteps: 1}`.
Events without a time or turn happen first, in the order listed. Grade from outside
with `l.Get`, and restart the service first, so that a repair has to be in the
files.

If the task is about a web page, `Views: []sim.View{{Name: "site", Address: "http://localhost/"}}`
films it for the user. It needs Chrome on their computer, and opens a page there that the agent
made, so say that and ask first. `--no-views` turns it off. It does not replace a `Grader`.
Filming loads the page about once a second. Leave the view out if the site counts visits, limits
requests, writes when a page is loaded or is graded from its access log.

### 3. Prove that it works, without a model

```sh
go run . check
go run . up --ttl 1h
```

`up` fails if the result differs from the declaration or if an agent could get
root; the message says what to change. After an edit run `up` again: only what
changed is rebuilt.

If there is a harness, `up` needs its variable to be set. For these steps any value
will do, for example `ANTHROPIC_API_KEY=unused go run . up`, because nothing is sent
until the harness runs.

Look around with `go run . run --root -- COMMAND` and `go run . run --as ops --
COMMAND`. `reset` goes back to a clean copy and clears the logs.

Then solve the scenario yourself with exactly the agent's access. `--try` runs a
script as the agent's user in place of the harness, with the real events and the
real grader. A task that its own user cannot solve, or that passes when nothing is
done, measures nothing.

```sh
go run . sim fix-nginx --keep --try '...the repair...'    # has to pass
go run . sim fix-nginx --keep --try true                  # has to fail
```

`sim` uses the host that is up already, and `--keep` leaves it up. The sandbox then
shows the state after grading, which includes what the grader did. Do not run
other commands in it during a `sim`; they would mix with the attempt.

If the user wants to look at a page, `go run . open 80` shows it on their computer
while the sandbox is up.

### 4. Run it

Estimate the model's cost for the question in rule 2. A small repair often takes 5
to 40 requests. Each request sends the whole conversation again, usually 20,000 to
50,000 tokens, most of them at the provider's lower price for cached input, and
gets 100 to 1,000 tokens back. The one run measured so far, this example with
`claude-sonnet-5-6`, took 5 requests, 98,703 tokens in and 851 out: $0.07. Look up
the model's current prices, including one for writing the cache if there is one, and
give a range:

    requests x (cached x cached price + new x input price + output x output price)

Say that it is an estimate, and that the hard limit is `MaxRequests`, not an amount
of money.

If the user says no, or is not there to ask, stop here: run `down` and report what
step 3 proved, the estimate, and the command that starts the real run. Say that the
harness has not run.

After the user agreed:

```sh
go run . sim fix-nginx --attempts 1 --ttl 1h
```

Every attempt leaves its files in `results/`, or in `--out DIR`: what the agent ran
and printed (`-transcript.log`), what it tried to reach (`-network.log`), the
harness's own event stream, and the events and grade. Without `--keep` the host is
removed afterwards. With it, `logs`, `logs --network` and `fetch PATH DIR` still
work, for the last attempt. End with `go run . down`.

To compare agents, name each with its model. Every attempt gets a new VM, so `--ttl` is
for one attempt, and `--host ssh` does not work:

```sh
go run . compare fix-nginx --attempts 5 --parallel 3 --ttl 1h \
  --agent claude-code=claude-sonnet-5-6 --agent codex=gpt-6.2-sol
```

The estimate in the question is then agents x attempts x the cost of one, plus the
machines. Each provider needs its own key in the environment. Prove the grader first
with scripts, which are free: `--try repair='...' --try nothing=true`. Attempts under BROKE
say nothing about the agent; report them separately. A cost that says `unknown` was not
reported by the agent and is not zero.

`compare` writes one folder: read `result.json` in it first. Its files are described in
RESULTS.md of the library. API keys are removed from them. Mark any other secret that you put
in the sandbox with `sandbox.Secret(value)`, and use made-up values where you can, because
one that the agent has changed is not found.

Without a scenario, `go run . run` runs the harness once in a sandbox that is up, if it
has a `Goal` of its own.
`sim` exits with 1 unless every attempt passed; the text says whether it failed or
broke.

### 5. Report

- The result: passed or not, the grader's notes, and what the agent did in one or two
  sentences, taken from the transcript.
- The cost: machine time times the hourly price, and for a model the requests and
  tokens that the command printed. Claude Code and Pi print an estimate in dollars.
  For Codex multiply the tokens by the provider's current price. Say that these are
  estimates.
- What is still running and when it expires. Check with `go run . list`.

If something failed, say so with the error. Do not present a run that broke as a
failed attempt of the agent.
