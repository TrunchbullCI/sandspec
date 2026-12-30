# Install sandspec in your AWS account

For Google Cloud, see [gcp/README.md](gcp/README.md).

Start a comparison from your laptop, close it, and collect the results later. The stack
runs everything in your own account, and nothing in it runs between comparisons.

**Status: untested.** This has never run on AWS. It is checked with `cfn-lint` and against
stand-ins for AWS.

**It needs sandspec v0.4.0, which is not out yet.** That will be the first release with the
runner and the laptop command. To try it earlier, use the full hash of a pushed commit that
has this folder, both as `SandspecVersion` in the stack and in place of `latest` in
`go install` below.

## Read this before you install

1. **A model key is in the memory of each attempt's VM,** outside the sandbox. The agent
   gets only a token for its own run. An agent that broke out of the sandbox through a flaw
   in the Linux kernel could read the key. Use keys with a spending limit.
2. **Events and graders run next to your keys.** They are ordinary programs in the
   repositories that you allow, and they could read every key in the stack and use the
   runner's permissions. Allow only repositories you trust, including everyone who can
   push to them.

## What it installs

| Part | What it does |
| --- | --- |
| Network | One of its own. It accepts no connections from the internet |
| Runner | A Fargate container for each comparison. It ends with the comparison |
| VM template | A new VM for each attempt, without a role. It accepts SSH from the runner only |
| Keeper | A small Lambda function that starts runners and removes leftovers |
| Secret | Your model keys, in Secrets Manager |
| Bucket | Results, private |

**Cost** in `us-east-1`, December 2026: $0.40 a month for the secret and $0.02 per GB of
results. A 10-minute attempt by itself costs about $0.02, and 15 of them three at a time
about $0.20. Models, logs and traffic are extra. A busy `t3` VM can cost up to $0.10 an
hour more.

## Install

You need permission to create roles in the account.

1. Download [aws/template.yaml](aws/template.yaml).
2. In the AWS console, choose your region and open **CloudFormation → Create stack → With
   new resources**. Choose **Upload a template file**.
3. Name the stack `sandspec` and enter the allowed repositories, such as
   `acme/shop-sims`. Only GitHub works.
4. Confirm that it may create roles, and create it.

Or from a terminal:

```sh
aws cloudformation deploy --stack-name sandspec --template-file deploy/aws/template.yaml \
  --capabilities CAPABILITY_IAM --parameter-overrides Repositories=acme/shop-sims
```

Then install the command for your laptop. It uses the `aws` command and its sign-in.

```sh
go install github.com/TrunchbullCI/sandspec/cmd/sandspec-cloud@latest
sandspec-cloud keys set ANTHROPIC_API_KEY     # asks for it, without showing it
```

For a private repository, also store a GitHub token as `GIT_TOKEN`. It needs to read that
repository and nothing else. The runner does not pass it to the simulation.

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

To let someone else start comparisons, attach the policy in the stack's **UserPolicy**
output to them. It does not let them read or change keys. Someone who can also push to an
allowed repository can still reach the keys, as described above.

## What each part may do

- **Attempt VMs** have no role.
- **The runner** may start VMs of one size from this stack's template, end VMs with this
  stack's tag, read the keys, and save results. It cannot attach a role to a VM or change
  the network.
- **The keeper** may start and stop this stack's runner and end this stack's VMs. It cannot
  read keys or results.
- Both can see the names and addresses of other VMs in the region, because AWS cannot
  limit that permission. They cannot touch them.

## If something goes wrong

- **A simulation crashes:** its runner removes the VMs that it left.
- **A runner dies:** the keeper removes its VMs as soon as no other runner is at work.
  Otherwise each VM ends when its `--ttl` is over, one hour by default.
- **Few VMs start at a time:** a new AWS account can have a low limit for vCPUs. Each
  attempt needs two with the default size. Service Quotas shows the limit.
- **"Unsupported instance type":** the stack uses the region's first availability zone, and
  a few zones lack some sizes. Choose another size.
- **`status` says "ended early" or "never started":** the runner's log group in CloudWatch
  has what it printed.

## Upgrade

In CloudFormation choose **Update → Replace existing template** and upload the new one.
Keys, results and running comparisons stay. A simulation always uses the sandspec version
in its own `go.mod`.

## Remove

```sh
sandspec-cloud remove             # the stack and its keys; results stay in their bucket
sandspec-cloud remove --results   # everything
```

Deleting the stack in the console does the same as the first line. Running comparisons end
and their VMs are removed first. The keys cannot be recovered. If you kept the results,
delete their bucket yourself when you no longer need it.
