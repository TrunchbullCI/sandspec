# Where to run it

Checked on 25 December 2026. The Fly column was measured with this library. The
boat.dev column comes from its documentation, because using it needs an account
with a card.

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

In Lima on a Mac mini a warm start takes 1.3 s and a reset 0.5 s.

Every new Machine builds from nothing. The next thing to do about that would be
keeping built layers in Fly's registry or on a volume, or on boat.dev starting
from a snapshot.

## Adding boat.dev

It would be another `host.Provider`: create with a TTL, list, destroy, and a way to
run `simbox connect` over SSH. `--host ssh:...` should already work with a VM that
you start by hand. Neither has been tried.
