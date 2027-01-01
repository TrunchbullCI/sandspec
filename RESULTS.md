# sandspec results, format 1

A comparison plays one simulation with several agents, several times each, and writes one folder. Everything a reader needs is in it. The folder is the same wherever the machines ran.

`compare --out DIR` writes it, or `CompareOptions.Out` in Go.

**An agent-made page is opened in a browser to film it.** If a scenario has `Views`, the library
opens those pages in Chrome on the computer that runs it. [The README](README.md#film-a-page) says
what that browser may do, and how to turn it off. The pictures in this folder show what an agent
made, so treat them as you would any image from a stranger.

```text
keep-it-up-20261227-213000/
  result.json                    the summary: read this first
  attempts/
    claude-code-claude-sonnet-5-6/
      1/
        events.jsonl             what happened, with times
        transcript.jsonl         every command and everything it printed
        connections.jsonl        every attempt to reach something
        output.jsonl             the agent program's own output
        view.jsonl               what the world looked like, if the author asked for it
        frames/9f2c41d07ab35e18.webp ...
      2/ ...
    codex-gpt-6-2-sol/ ...
```

## Rules for all files

- UTF-8. `.jsonl` files hold one JSON object per line.
- Times are RFC 3339 in UTC. Names ending in `_ms` are whole milliseconds.
- **`null` means "not known" or "does not apply". It never means zero.** An unknown cost must not be shown as $0.
- Every field listed here is present, unless it is marked *optional*.
- Ignore fields you do not know. New fields can be added without a new `format_version`. Removing a field or changing its meaning raises it. Refuse a version you do not know.
- The library replaces `result.json` after every attempt, so the folder of a run that was stopped is readable. `finished_at` is `null` until all planned attempts are over.

## result.json

| Field | Type | Meaning |
| --- | --- | --- |
| `format` | string | always `sandspec/results` |
| `format_version` | integer | `1` |
| `id` | string | random, new for every run |
| `created_by` | string | the library's version |
| `started_at`, `finished_at` | time, time or null | |
| `simulation` | object | what was played |
| `version` | object | exactly which version of it |
| `host` | object | where it ran |
| `limits` | object | of the sandbox: `memory_bytes`, `cpus`, `processes`, `disk_bytes` |
| `plan` | object | `attempts_per_agent`, `parallel` |
| `agents` | array | in the order they were given |
| `attempts` | array | one for each attempt that is over, sorted by agent and number. Fewer than planned when the run was stopped |

### simulation

| Field | Type | Meaning |
| --- | --- | --- |
| `name` | string | lowercase letters, digits and dashes |
| `module`, `package` | string or null | the Go module and package that declare it |
| `mode` | object | `kind` is `turn-based` or `dynamic`. Turn-based has `max_steps`. Dynamic has `duration_ms`, `tick_ms` and `clock`: `wall`, or `stepped` when the sandbox stands still while an agent thinks |
| `participant` | string | the seat that the compared agents take |
| `goal` | string | what the agent is asked to do |
| `events` | array | planned events: `name`, and when: `at_ms` or `turn`, both null for one before the start. An event with a condition can happen later than that, or never |
| `checks` | array of strings | names of the checks |
| `views` | array | what was to be filmed, empty when nothing was: `name` (lowercase letters, digits and dashes), `address` as seen in the sandbox, such as `http://localhost/`, `width` and `height` in pixels |

### version

| Field | Type | Meaning |
| --- | --- | --- |
| `fingerprint` | string or null | `sha256:` and 64 hex digits, over the program's own source files, `go.mod`, `go.sum` and the lock file. The agents are not part of it |
| `label` | string or null | a readable version the author chose |
| `commit` | string or null | the Git commit |
| `modified` | boolean or null | the source had changes that are not in the commit |
| `locked` | boolean | a lock file fixed the base image and packages before the run |

**Results are comparable only if `simulation.name` and `version.fingerprint` are both equal.** A `null` fingerprint equals nothing. The fingerprint does not cover files that the program reads while it runs, unless they are embedded.

### host

`provider` (`fly`, `aws`, `gcp`, `lima`, `ssh` or a name of the author's own), `region`, `size` (string or null), `arch` (`amd64` or `arm64`, or null if no machine started) and `new_vm_per_attempt` (boolean). Addresses and machine IDs are left out.

### agents[]

| Field | Type | Meaning |
| --- | --- | --- |
| `id` | string | unique here, and the name of its folder: lowercase letters, digits and dashes |
| `name` | string | to show to people |
| `kind` | string | `harness`: a coding agent in the sandbox. `model`: a model that sandspec asks for each command. `script`: a stand-in without a model |
| `program`, `program_version` | string or null | such as `claude-code`, `2.1.358` |
| `model` | string or null | as the provider calls it |
| `other_models` | array of strings | that it may use too |
| `tools` | array of strings or null | the only ones it may use; null means all |
| `max_requests`, `max_turns`, `timeout_ms` | integer or null | its limits |

### attempts[]

| Field | Type | Meaning |
| --- | --- | --- |
| `agent` | string | an `agents[].id` |
| `number` | integer | from 1 for each agent |
| `seed` | integer | the same for attempt *n* of every agent |
| `status` | string | `passed`, `failed` or `error` |
| `grade` | object or null | `pass` (boolean), `score` (number, normally 0 to 1), `notes` (string). Null exactly when `status` is `error` |
| `error` | object or null | `stage` and `message`. Set exactly when `status` is `error` |
| `started_at` | time | when its machine was asked for |
| `setup_ms` | integer or null | until play began |
| `play_ms` | integer or null | from then until the agent and the clock stopped. Grading is not included |
| `end` | string or null | `done`, `limit` (time or steps ran out) or `forfeit` (the agent did not act in time) |
| `steps` | integer | turns or ticks |
| `base_image` | string or null | with its digest |
| `agent_finished` | boolean or null | what the agent program says about itself. False when it failed or was cut off, and its attempt can still have a grade |
| `agent_error` | string or null | why |
| `checks` | object | by name: `passed` and `total` samples, `failure` (the last sample's, or null), and `left_out`: samples that are not in `total`, because the connection to the VM did not bring them. It is *optional*: folders written before it have none |
| `usage` | object or null | null for a script |
| `secrets_removed` | integer | how many times a secret was replaced in this attempt's files and texts |
| `recording` | object or null | how the filming went. Null without views, or if play never began |
| `files` | object | `events`, `transcript`, `connections`, `output`, `view`: each null or a file |

**An `error` says nothing about the agent:** the machine, the sandbox, an event or the grader broke. Leave these attempts out of pass rates and averages, and show how many there were. Pass rate = `passed` / (`passed` + `failed`).

`error.stage` is `host` (no machine), `sandbox` (it did not start), `play`, `grade` or `stopped` (somebody ended the run).

`usage`:

| Field | Type | Counted by |
| --- | --- | --- |
| `requests` | integer or null | sandspec, outside the sandbox |
| `input_tokens`, `output_tokens` | integer or null | the agent program. Input includes cached tokens |
| `turns` | integer or null | the agent program |
| `cost_usd` | number or null | the agent program. An estimate, not a bill |
| `cost_source` | string or null | `agent`, or null without a cost |

`recording`:

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | string | `complete`, `truncated` (a limit was reached, and what came later is missing) or `failed` (the camera broke or was not used; what it saw before that is there) |
| `error` | string or null | why it failed |
| `pictures` | integer | image files |
| `bytes` | integer | their size together |

A failed or truncated recording says nothing about the attempt. Its grade stands.

A file: `path` (relative to the folder, with `/`), `sha256` (hex), `bytes`, `truncated` (boolean: the log was full and its end is missing). Check the hashes when you read a folder, and refuse a path that is absolute or contains `..`.

## events.jsonl

Each line has `time`, `at_ms` (since play began, and negative for what was done to the sandbox before that), `type`, and:

| `type` | Fields | Meaning |
| --- | --- | --- |
| `start` | | play begins. `at_ms` is 0 |
| `event` | `name` | an event of the scenario has happened |
| `check` | `name`, `passed`, `detail` (string or null) | a check's first sample, and each time its result changed. The time is when the sample was due, not when the answer arrived. Totals are in `result.json` |
| `turn` | `participant`, `turn`, `asked_at_ms`, `result`, `detail` (string or null) | an answer. `result` is `acted`, `rejected`, `missed` or `left`. A harness works on its own and has one turn. Answers that did nothing are left out, and so is saying again that there is nothing left to do |
| `end` | `reason` | as `end` in `result.json` |
| `grade` | `pass`, `score`, `notes` | |
| `error` | `stage`, `message` | the attempt broke |

Unknown types can appear later; skip them.

## transcript.jsonl

What ran as an agent, recorded outside the sandbox. Each line has `time`, `run` (a number for each command), `user`, and exactly one of:

- `start`: array of strings, the command
- `out` or `err`: string, a piece of its output. Pieces can end in the middle of a line, so join those of one `run` in order
- `exit`: object with `code`, and *optional* `signal`, `out_of_memory`, `reason`, `lost` (the sandbox failed, so the exit says nothing about the command)

A harness is one command. The commands it runs itself are in its output.

## connections.jsonl

| Field | Type | Meaning |
| --- | --- | --- |
| `time` | time | |
| `protocol` | string | `tcp`, `udp`, `dns`, `icmp`, `model` (a request to a model), `proxy` (one to a declared service) or another name |
| `allowed` | boolean | |
| `address`, `port`, `name` | *optional* | where to. For `model` and `proxy`, `name` is the host and path |
| `method`, `user` | *optional* | of a request to a proxy |
| `status` | *optional* | a rule answered by itself with this status, and nothing was forwarded |
| `rule`, `reason` | *optional* | the rule that decided, or why it was refused |

## output.jsonl

What a harness printed, unchanged except for secrets. Its shape belongs to that program and can change with its version, so treat it as text you may be able to read. Null for models and scripts.

## view.jsonl

What the world looked like, taken from outside the sandbox. The agent has no access to the camera, but it can change what there is to see. Each line is a change; a view stays as it was until its next line.

| Field | Type | Meaning |
| --- | --- | --- |
| `time`, `at_ms` | time, integer | as in `events.jsonl`. When the picture was taken |
| `view` | string | a `simulation.views[].name` |
| `state` | string | `page`: something answered, also with an error page. `no_answer`: there was nothing to show, because nothing answered, the page was not drawn in time, or it led to another address |
| `status` | integer or null | the HTTP status of the page |
| `detail` | string or null | why there was nothing to show |
| `image` | object or null | null for `no_answer`, so the reader shows that in its own words |

`image` has `path`, `sha256` and `bytes` like a file, and `media_type` (`image/webp`, `image/png` or `image/jpeg`), `width` and `height`. **Several lines can name the same image**, because a page that recovers often looks as it did before.

- **An image file may be missing.** Whoever passed the folder on can leave pictures out; `view.jsonl` stays as it is. Say "picture left out" there, and do not refuse the folder. An image that is present must match its hash.
- The page is opened anew about once a second, without cookies, so a page that needs a sign-in shows that. The last picture is taken as play ends, while grading may have begun.
- Changes that come and go between two pictures are not seen. Use `events.jsonl` for exact times of checks and events.
- A picture shows what the agent made of the page. Treat it as you would any image from a stranger, and make clear that its text is not yours.

## Secrets

Before anything is written, sandspec replaces these with `[secret removed]` in every file and text: API keys of agents and proxies, tokens made for the run, and values the author marked with `sandbox.Secret`. It finds them as written and as JSON writes them. It cannot find a secret that an agent changed, for example by encoding it, so scan again before you publish a folder.

**Pictures are not searched.** If a page shows a secret, it is in the picture, and nothing removes it. Look at the pictures before you publish them, or leave out `frames/`.

The folder holds no source files and no grader. The goal, event names and grader's notes are in it, and a transcript has whatever the agent printed.
