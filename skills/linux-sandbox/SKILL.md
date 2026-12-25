---
name: linux-sandbox
description: Declares a Linux sandbox in Go (packages, users, files, systemd services, network rules, coding agents such as Codex or Claude Code), runs it on a throwaway remote VM, and reports results and cost. Use when asked for a disposable server or test environment, to break something for an agent to fix, to evaluate an agent on a real Linux system, or to control what a sandboxed program can reach.
---

# Linux sandbox

Turn a request such as "a server with a broken nginx that Codex has to fix" into
a Go declaration, check it, run it remotely, and report what happened and what it
cost.

## Rules

1. **Ask before spending more than $0.25 in total on machines.** A default Fly
   Machine costs about $0.02 an hour, so one sandbox for an hour or two needs no
   question. State the size, time and estimate when you do ask.
2. **Always ask before a real model run.** `run` without a command, and `sim` with
   a harness or a `Model`, spend money on the user's API key. Say which model, how
   many attempts and what limits it, and give an estimate. A yes covers what you
   described and nothing more.
3. **Never apply setup to the user's own machine.** Use `--host fly`, or `--host
   lima` on a Mac if they prefer local. Use `--host ssh:... --throwaway` only when
   the user said that this machine can be thrown away.
4. **Always give a `--ttl` that fits, and run `down` when you are done**, unless the
   user wants to keep it. Then say when it expires.
5. **Never write an API key** into code, a file or a command. Declare
   `harness.KeyFromEnv("NAME")` and ask the user to set the variable.
6. The agent in the sandbox never gets root. Do not work around a refusal; give
   it file access through a group and `Permission` for single service actions.

## Steps

### 1. Set up a module

Needs the Go toolchain, and for Fly the `fly` command, signed in (`fly auth
whoami`). The library is not published, so point to a local checkout. This file is
in it, at `skills/linux-sandbox/SKILL.md`.

```sh
mkdir my-sandbox && cd my-sandbox && go mod init my-sandbox
go mod edit -replace example.com/simulation-go=/path/to/checkout
go mod edit -require example.com/simulation-go@v0.0.0
# write main.go, then:
go mod tidy
```

### 2. Write the declaration

Start from [example/main.go](example/main.go), a complete sandbox with a fault, a
harness and a grader. For the exact fields run `go doc -all
example.com/simulation-go/sandbox` in the module, and `go doc` for
`example.com/simulation-go` and `.../harness`. Do not guess names.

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
  affected, and a harness reaches its provider without being listed.
- **`Run` works while services are not running.** To break something that has to be
  running, use an event in a `Scenario`.
- **`Pip` and `Npm` need `Into(dir)` and `As(user)`**, and their runtime from `Apt`:
  `python3-venv`, or `nodejs` and `npm`.
- **Harness versions must be exact.** Look one up with `npm view @openai/codex
  version` or `npm view @anthropic-ai/claude-code version`. `MaxTurns` and `Tools`
  work for Claude Code only; for Codex use `MaxRequests` and `Timeout`.

For a task to solve, declare a `sim.Scenario`: `Events` break things, `Participants`
act, `Grader` decides. A harness takes one turn (`TurnBased{MaxSteps: 1}`) with an
`ActionTimeout` longer than its own `Timeout`. Grade from outside with `l.Get`, and
restart the service first, so that a repair has to be in the files.

### 3. Prove that it works, without a model

```sh
go run . check
go run . up --ttl 1h
```

`up` fails if the result differs from the declaration or if an agent could get
root; the message says what to change. After an edit run `up` again: only what
changed is rebuilt.

If there is a harness, `up` needs its variable to be set. For these steps any value
will do, for example `OPENAI_API_KEY=unused go run . up`, because nothing is sent
until the harness runs.

Then solve the task yourself with exactly the agent's access. A task that its own
user cannot solve measures nothing.

```sh
go run . run --root -- sh -c '...the fault...'
go run . run --as ops -- curl -s localhost        # it is broken
go run . run --as ops -- sh -c '...the repair...'
go run . run --as ops -- curl -s localhost        # it is repaired
go run . reset
```

### 4. Run it

After the user agreed to the cost:

```sh
go run . sim fix-nginx --attempts 1 --ttl 1h --keep --log log.jsonl
go run . logs              # what the agent did
go run . logs --network    # what it tried to reach, refused attempts included
go run . fetch /srv/web out/
go run . down
```

Without a scenario, `go run . run` runs the harness once in a sandbox that is up.
Without `--keep`, `sim` removes its host afterwards, and the logs with it.

### 5. Report

- The result: passed or not, the grader's notes, and what the agent did in one or two
  sentences, taken from the logs.
- The cost: machine time times the hourly price, and for a model the requests and
  tokens that the command printed. Claude Code prints its own estimate in dollars.
  For other harnesses multiply the tokens by the provider's current price. Say that
  these are estimates.
- What is still running and when it expires. Check with `go run . list`.

If something failed, say so with the error. Do not present a run that broke as a
failed attempt of the agent.
