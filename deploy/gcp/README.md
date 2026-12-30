# Install sandspec in your Google Cloud project

Start a comparison from your laptop, close it, and collect the results later. Everything
runs in your own project, and nothing in it runs between comparisons.

**Status: untested.** This has never run on Google Cloud. It is checked with Terraform's
`validate` and `plan`, and with the real `gcloud` command against a stand-in for Google's
servers.

**It needs sandspec v0.4.0, which is not out yet.** That will be the first release with the
runner and the laptop command. To try it earlier, use the full hash of a pushed commit that
has this folder: check it out before you run `install.sh`, add `sandspec_version=<hash>`, and
put it in place of `latest` in `go install` below.

## Read this before you install

1. **A model key is in the memory of each attempt's VM,** outside the sandbox. The agent
   gets only a token for its own run. An agent that broke out of the sandbox through a flaw
   in the Linux kernel could read the key. Use keys with a spending limit.
2. **Events and graders run next to your keys.** They are ordinary programs in the
   repositories that you allow, and they could read every key and use the runner's
   permissions. Allow only repositories you trust, including everyone who can push to them.
3. **Anyone who may start comparisons can reach the model keys.** Starting a runner needs
   the right to act as its account, and that account reads the keys. Only let people start
   comparisons whom you would give the keys to.
4. **Use a project of its own.** Google Cloud can limit some permissions only by the start
   of a VM's name, and sandspec gives VMs that it starts from a laptop the same names.
5. **Removing the installation deletes the results.** Fetch those you want to keep first.

## What it installs

| Part | What it does |
| --- | --- |
| Network | One of its own. It accepts no connections from the internet |
| Runner template | A new VM for each comparison. It deletes itself when the comparison ends |
| VM template | A new VM for each attempt, without a service account. It accepts SSH from the runner only |
| Secret | Your model keys, in Secret Manager |
| Bucket | Results, private |
| Setup bucket and account | What Google's Infrastructure Manager uses to install and remove the rest |

**Cost** in `us-central1`, December 2026: about $0.04 an hour for each VM with its disk and
address, and $0.02 per GB of results a month. The secret is free or $0.06 a month. Models,
logs and traffic are extra. A comparison needs its runner's VM as well as those of the
attempts.

## Install

You need the `gcloud` command, signed in as an owner of the project, and billing turned on.

```sh
git clone https://github.com/TrunchbullCI/sandspec
sandspec/deploy/gcp/install.sh <project> acme/shop-sims
```

The second argument lists the allowed repositories, separated by commas. Only GitHub works.
Settings from [variables.tf](variables.tf) can follow, such as `zone=europe-west1-b` or
`max_parallel=5`.

Then install the command for your laptop. It uses `gcloud` and its sign-in.

```sh
go install github.com/TrunchbullCI/sandspec/cmd/sandspec-cloud@latest
export SANDSPEC_CLOUD=gcp                     # or add --cloud gcp each time
sandspec-cloud keys set ANTHROPIC_API_KEY     # asks for it, without showing it
```

It uses `gcloud`'s current project. `--project` chooses another. For a private repository,
also store a GitHub token as `GIT_TOKEN`. It needs to read that repository and nothing else.
The runner does not pass it to the simulation.

If you manage your project with Terraform, you can use this folder as a module instead.

## Use

In the folder of your simulation, with everything committed and pushed:

```sh
sandspec-cloud start fix-the-shop --agent claude-code=<model> --agent codex=<model> \
  --attempts 5 --parallel 3
```

It prints the name of the run. You can close the laptop now. The simulation's `go.mod` has to
name sandspec v0.2.0 or later.

```sh
sandspec-cloud status             # recent runs
sandspec-cloud status <run>       # one run, with the end of its log
sandspec-cloud fetch <run>        # download the results folder, also while it runs
sandspec-cloud stop <run>         # finished attempts are kept
```

`--try nothing=true` in place of `--agent` runs a script without a model. Use it for the
first run: it costs a few cents and shows whether everything works.

Comparisons in the cloud are not filmed yet: attempts with `Views` are played and graded as
usual, and their `recording` in the results says `failed`.

To let someone else start comparisons, install again with
`'starters=["user:ana@example.com"]'`, and read point 3 above first.

## What each part may do

- **Attempt VMs** have no service account.
- **The runner** may create and delete VMs whose names start with `simbox-`, delete runner
  VMs, use this network, read the keys, and save results. It cannot give a VM an account.
- **The installer's account** can change networks, VMs, roles and storage in the project.
  Only Infrastructure Manager uses it, and `remove` deletes it.
- The runner can see the names and addresses of other VMs in the project, because Google
  Cloud cannot limit that permission.

## If something goes wrong

- **A runner crashes:** its VM removes the attempts' VMs, saves what there is, and deletes
  itself.
- **A runner's VM dies altogether:** each attempt's VM ends when its `--ttl` is over, one
  hour by default. Google Cloud deletes the runner's VM at its time limit, one hour after
  `max_hours`.
- **Few VMs start at a time:** a new project can have a low quota for CPUs or addresses.
  The console shows it under **IAM & Admin → Quotas**.
- **`status` says "failed" soon after the start:** `status <run>` shows the log.

## Upgrade or change settings

Run `install.sh` from the newer version again. Name every setting that is not the default,
because those you leave out go back to it. Keys and results stay.

## Remove

```sh
sandspec-cloud remove --results
```

This ends running comparisons and deletes everything in the table above, with the keys and
all results. The Google Cloud APIs that were turned on stay on, which costs nothing. If you
installed with Terraform yourself, run `terraform destroy` after it.
