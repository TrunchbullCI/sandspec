# Where to run it

Checked on 25 December 2026. The Fly column was measured with this library. The
boat.dev column comes from its documentation, because using it needs an account
with a card.

Fly, boat.dev, and [your own AWS or Google Cloud account](#aws-and-google-cloud).

**Use Fly for now.** Everything the library needs works there, it is tested, and a
Machine that destroys itself after a set time is a built-in feature. boat.dev
looks good on paper and costs the same per hour for twice the memory. It is worth
a trial when many runs in parallel matter.

| | Fly Machines | boat.dev |
| --- | --- | --- |
| What you get | Firecracker VM, root, kernel 6.12.123-fly | Full Ubuntu VM with its own kernel, sudo for root ([docs](https://docs.boat.dev/machines/virtualization)) |
| systemd | Works in the sandbox, in 0.5 s. The Machine itself runs Fly's program as PID 1 | Runs in the VM ([concepts](https://docs.boat.dev/concepts.md)); the library would still boot its own |
| Cgroups | Memory and process limits on v2, CPU on v1. The helper sets this up | Not documented |
| Packet filtering | No `owner` match or `LOG` target in the kernel. The library does not need them | Not documented. Has a network policy of its own, enforced by the host |
| Latency, loss, bandwidth | Work; the library does them in user space | Should work the same way |
| Own base image | Any image, but the library brings its own | No. Install, save a snapshot and start from it ([FAQ](https://docs.boat.dev/faq.md)) |
| Nested virtualization | Not relied on | Yes, `/dev/kvm` in every VM |
| 2 shared vCPUs | 2 GB: $13.39 for 30 days, about $0.019 an hour ([pricing](https://docs.fly.io/about/pricing)) | 4 GB: $0.018 an hour ([pricing](https://docs.boat.dev/pricing)) |
| Fixed cost | None | $20 a month, all of it usable as VM time |
| Outgoing traffic | $0.02 per GB in North America and Europe | Not billed |
| Runs at once | Free plan: up to 3 Machines | $20 plan: 100, with 60 starts an hour and 200 a day |
| Expiry | `--rm` and a timer as the main process | `--ttl`. It stops the VM and keeps the disk |
| Trial | $1 of credit without a card | 7 days with a card: 25 hours, 2 at once |

## Time from a declaration to a ready sandbox

`examples/shop` on Fly, `shared-cpu-2x` with 2 GB in `iad`, started from a Mac:

| Step | First time | Same Machine again | Reset between attempts |
| --- | --- | --- | --- |
| Helper is compiled, Machine starts, helper is copied | 23 to 38 s | - | - |
| Packages, users, files | 27 to 30 s | 0.2 s | - |
| systemd boots | 0.5 s | 0.5 s | 0.5 s |
| Checked against the declaration | 0.3 s | 0.3 s | 0.4 s |
| **Total, with connecting** | **53 to 71 s** | **about 4 s** | **about 1 s** |

Two other declarations, with a coding agent to install, took about 90 s.

In Lima on a Mac with Apple silicon a warm start takes 1.3 s and a reset 0.5 s.

Every new Machine builds from nothing. The next thing to do about that would be
keeping built layers in Fly's registry or on a volume, or on boat.dev starting
from a snapshot.

## Adding boat.dev

It would be another `host.Provider`: create with a TTL, list, destroy, and a way to
run `simbox connect` over SSH. `--host ssh:...` works with an ordinary Ubuntu VM and
should work with one that you start there by hand. That has not been tried.

## AWS and Google Cloud

`--host aws` and `--host gcp` work like `--host fly`: a VM per sandbox in your own
account, with the sign-in that the `aws` or `gcloud` command already has.

**Neither has run on the real cloud yet.** The providers are tested against programs
that stand for `aws`, `gcloud` and `ssh`. Beyond that, on 26 December 2026:

- the real `aws` and `gcloud` programs accepted every argument, offline;
- the file that configures a new VM ran on Ubuntu 26.04 in Lima. The library then
  connected, ran a scenario and removed it over real SSH, with a pretend `aws`. The VM
  turned itself off on time.

Expect small faults in the first real run, for example a missing permission.

| | AWS | Google Cloud |
| --- | --- | --- |
| Default VM | `t3.medium`, 2 vCPUs, 4 GB | `e2-medium`, 2 shared vCPUs, 4 GB |
| Price per hour | $0.0416 in `us-east-1` | $0.0335 in `us-central1` |
| Disk, public address | 16 GB $0.002, $0.005 | 20 GB $0.003, $0.005 |
| **Together, per hour** | **about $0.05** | **about $0.04** |
| System | Ubuntu 26.04, Canonical's image | the same |
| Choose with | `--region eu-west-1 --size t4g.medium` | `--region europe-west4-b` (a zone) `--size e2-standard-2` |
| End of life | The VM turns itself off, which terminates it and deletes its disk | Google Cloud deletes the VM and its disk |

These are list prices without outgoing traffic. A `t3` that is busy all the time costs
up to $0.10 an hour more, because it uses more processor time than its price includes.
The VM has 4 GB because a full Ubuntu runs next to a sandbox of up to 1.5 GB.

### What protects the VM and the account

- **The way in is SSH, open to the public address of your computer only.** That needs
  the fewest parts: AWS's own tunnel needs a role on the VM or an endpoint in the
  network, Google's needs one more API and role, and the VM needs a public address
  anyway to download packages. When your address changes, the next command moves the
  opening. Networks where many people share an address share that opening too; the key
  still keeps them out.
- On Google Cloud the default network lets the whole internet use SSH. Two rules for
  our VMs come before that one: allow your address, deny everything else.
- The SSH key is made for this and stays in `simbox/cloud` in your configuration
  directory. The VM gets its host key from your computer, so the first connection is
  already verified. API keys travel over it.
- **The VM has no role and no service account**, so nothing on it can act in your
  account. The sandbox cannot reach the metadata address, whatever its rules say.
- **It ends without your computer.** On AWS the timer is set at the first boot, and `up`
  removes a VM that does not have it. If your computer stops during that minute and
  the first boot fails as well, the VM stays; `list` shows it.
- `list` and `down --all` see only what this computer created, by its tag. On AWS they
  look at one region. `down --all` also removes the security group or the firewall
  rules, which cost nothing.

### A network of your own

By default the VMs use the account's default network and an opening that this library
makes. If the network is already set up, and the program that starts the VMs may not change
it, name a template in `SIMBOX_TEMPLATE`, or in `Template` of `host.AWS` and `host.GCP`:

| | AWS | Google Cloud |
| --- | --- | --- |
| `SIMBOX_TEMPLATE` | a launch template and its version, `lt-0123456789abcdef0:4` | the name or URL of an instance template |
| The template decides | image, disk, security group, network, metadata options, and what turning off does | image, disk, network, tags, service account |
| Still set for each VM | size, first boot, tags | size, first boot, labels, end of life |

- SSH goes to the VM's **private** address, so run the program inside that network. The
  template has to let SSH in from there.
- Nothing asks for your public address, and no security group or firewall rule is
  created, changed or removed.
- The image has to be Ubuntu 26.04 for the processor of `--size`, with cloud-init.
- **On AWS set `InstanceInitiatedShutdownBehavior` to `terminate`** and
  `DeleteOnTermination` on the disk. Without them a VM that reaches its end only stops, and
  its disk keeps costing money.
- Give the VM no role and no service account. The protections above are the template's
  to keep.
- On Google Cloud, labels given for a VM replace those of the template instead of adding to
  them, so the template's labels are read first and passed on. That needs
  `compute.instanceTemplates.get` and `compute.instanceTemplates.useReadOnly`. Metadata of the
  template is replaced: put nothing there that the VM needs.

### Permissions on AWS

The account needs a default VPC. `run-instances` finds Ubuntu through a public
parameter of Canonical, which needs `ssm:GetParameters`. No `iam:PassRole` means
that nobody can attach a role to a VM this way.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Resource": "*", "Action": [
      "ec2:DescribeInstances", "ec2:DescribeSecurityGroups", "ec2:RunInstances", "ec2:CreateSecurityGroup"]},
    {"Effect": "Allow", "Resource": "arn:aws:ssm:*::parameter/aws/service/canonical/*", "Action": "ssm:GetParameters"},
    {"Effect": "Allow", "Resource": "*", "Action": "ec2:CreateTags",
      "Condition": {"StringEquals": {"ec2:CreateAction": ["RunInstances", "CreateSecurityGroup"]}}},
    {"Effect": "Allow", "Resource": "*", "Action": [
      "ec2:TerminateInstances", "ec2:DeleteSecurityGroup",
      "ec2:AuthorizeSecurityGroupIngress", "ec2:RevokeSecurityGroupIngress"],
      "Condition": {"Null": {"aws:ResourceTag/simbox-owner": "false"}}}
  ]
}
```

### Permissions on Google Cloud

The project needs the Compute Engine API and its default network. Make a custom role
with these, or use `roles/compute.instanceAdmin.v1` with
`roles/compute.securityAdmin`, which allow more:

```text
compute.disks.create            compute.instances.create       compute.networks.updatePolicy
compute.firewalls.create        compute.instances.delete       compute.projects.get
compute.firewalls.delete        compute.instances.get          compute.subnetworks.use
compute.firewalls.get           compute.instances.list         compute.subnetworks.useExternalIp
compute.firewalls.list          compute.instances.setLabels    compute.zoneOperations.get
compute.firewalls.update        compute.instances.setMetadata  compute.zones.list
compute.globalOperations.get    compute.instances.setTags
```

Both lists come from the documentation and have not been tried.
