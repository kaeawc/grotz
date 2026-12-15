# grotz

[Buildfarm](https://github.com/buildfarm/buildfarm), a remote cache and remote execution for Bazel,
on one [Fly.io](https://fly.io) machine that sleeps when nobody builds. For one person's projects.

One image holds Valkey (Buildfarm's Redis), the Buildfarm server, one worker (Ubuntu 24.04, GCC 13, git) and a small proxy.
Buildfarm can't check who is connecting, so the proxy does: every call needs a key. The machine stops
after 10 minutes without a call that has it, and the next call starts it again. The cache is on a
volume and stays.

## What it costs

[Fly's prices](https://fly.io/pricing.md) in Virginia on 13 December 2026, for a month with 40 hours awake:

| | | |
| --- | --- | --- |
| Machine, performance-16x, 32 GB | 40 h × $0.7332 | $29.33 |
| Volume | 50 GB × $0.15 | $7.50 |
| Image while asleep | 1.4 GB × $0.15 | $0.21 |
| Outgoing traffic | 10 GB × $0.02 | $0.20 |
| | | **$37.24** |

Asleep all month it is $7.71. A single build costs at least 10 minutes awake, 12 cents. If something
keeps it awake all month, the machine is 730 h × $0.7332 = $535.24, so set a spending alert.
Anyone who knows the address can wake it for 2 minutes at a time, which is why the name below is random
and kept secret.

## Set up

You need `fly` and `gh`, both signed in, and a copy of this repository on GitHub. In a fork, first turn on
workflows in its Actions tab.

```bash
repo=YOUR_NAME/grotz # the copy; in a fork, gh would take the original
app=grotz-$(openssl rand -hex 6)
key=$(openssl rand -hex 32)
fly apps create "$app"
fly ips allocate-v4 --shared --app "$app"
printf 'GROTZ_KEY=%s\n' "$key" | fly secrets import --stage --app "$app"
fly tokens create deploy --app "$app" --expiry 8760h | gh secret set FLY_API_TOKEN --repo "$repo"
printf '%s' "$app" | gh secret set FLY_APP --repo "$repo"
gh workflow run deploy.yml --repo "$repo"
printf 'build:fly --remote_executor=grpcs://%s.fly.dev\nbuild:fly --remote_header=x-grotz-key=%s\n' "$app" "$key"
```

Without the shared IPv4, the first deploy would add an IPv6 address of its own and print it in the public log.

The last line prints what goes into `user.bazelrc` in each project. Keep that file out of git. When the
workflow is done, check the server with `GROTZ_KEY=$key test/smoke.sh "grpcs://$app.fly.dev"`.

In the project's `.bazelrc`:

```
build:fly --extra_execution_platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --extra_toolchains=@toolchains_buildbuddy//toolchains/cc:ubuntu_gcc_x86_64
build:fly --platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --jobs=32
build:fly --remote_download_minimal
build:fly --remote_timeout=10m
build:fly --remote_header=x-grotz-client=OWNER/REPO/laptop
build:fly-readonly --config=fly
build:fly-readonly --noremote_upload_local_results
try-import %workspace%/user.bazelrc
```

and in `MODULE.bazel` (the module only describes the compiler; it doesn't need BuildBuddy):

```
bazel_dep(name = "toolchains_buildbuddy", version = "0.0.4")

buildbuddy = use_extension("@toolchains_buildbuddy//:extensions.bzl", "buildbuddy")
buildbuddy.platform(buildbuddy_container_image = "UBUNTU24_04_IMAGE")
buildbuddy.gcc_toolchain(gcc_major_version = "13")
```

Then `bazel test --config=fly //...`.

### One for each tenant

`tenant.sh` does the same for a program to run (it needs `fly` and `openssl`, not `gh`): one app, volume and
key for each tenant, so no tenant shares a cache with another.

```bash
./tenant.sh create acme           # prints the app, its URL and the lines for user.bazelrc
./tenant.sh show acme             # prints them again
./tenant.sh rotate-key acme       # a new key, which restarts the machine; prints the lines
./tenant.sh destroy acme --yes    # removes the app and its volume
```

`create` makes `grotz-<12 random hex digits>`, allocates the shared IPv4, stages `GROTZ_KEY` and runs
`fly deploy` from this copy of the repository; the volume comes from `[mounts]` and `primary_region` in
`fly.toml`. It refuses a tenant that exists. The name and key go to stdout only; what `fly` prints is shown
only if a step fails, with both blotted out. The tenant, its app and key are kept in
`$GROTZ_TENANT_DIR` (default `~/.config/grotz/tenants`), one file for each, mode 600. Set `GROTZ_FLY_ORG` to create
apps in an organization. `--dry-run` before the subcommand prints the `fly` commands, with the key
blotted out, and changes nothing.

### Who writes results

There is one key, and everyone who has it can store results. By
[decision](https://github.com/tinkworks/grotz/issues/15), only two kinds of client do:

| Client | Writes results? | Flags |
| --- | --- | --- |
| CI on `main` | yes | `--config=fly` |
| The owner's laptop | yes | `--config=fly` |
| Pull request jobs | no | `--config=fly-readonly` |
| Lanes and agent workers | no | `--config=fly-readonly` |

`--noremote_upload_local_results` (the whole of `fly-readonly`, besides `fly`) stops Bazel from
uploading the results of actions it ran on its own machine. It does not stop the rest:

- With remote execution, an action runs on grotz, and grotz stores its result. The flag doesn't change
  that. Only a client that doesn't execute remotely (`--remote_cache` instead of `--remote_executor`)
  is fully read-only.
- Bazel still uploads the inputs of actions that run on grotz, and still reads everything.
- Nothing checks it. A client that leaves the flag out writes, because the key allows it. This is a
  convention, not enforcement: grotz has no read-only key.

A pull request can change `.bazelrc` and the workflow, so this holds only for pull requests you trust.
Revisit it when [mek](https://github.com/tinkworks/mek) runs pull requests from strangers.

`x-grotz-client` says who is calling, as `owner/repo/kind` with kind one of `laptop`, `ci`, `lane` or
`mek` (a CI workflow or a lane sets it with `--remote_header=x-grotz-client=OWNER/REPO/ci` on the
command line, which comes after the `.bazelrc`). It is only recorded in the history, never checked and
never used to decide anything: anyone with the key can write anything there. The proxy keeps printable
ASCII only, trimmed, at most 200 bytes. It is optional.

### From another Fly app

A machine of another app in the same Fly organization, CI runners for example, can call grotz without
going through the internet. Give grotz a private address once:

```bash
fly ips allocate-v6 --private --app "$app"
```

and point Bazel there:

```
build:fly --remote_executor=grpc://APP.flycast:8081
```

Traffic between machines in the same region is free, so put those machines in `iad` too. Use
`.flycast`, not `.internal`: only the first goes through Fly's proxy, which wakes grotz. The key is
needed all the same.

## Turn it off

```bash
fly scale count 0 --app "$app"   # nothing can wake it; deploy again to turn it on
fly apps destroy "$app"          # deletes it, with its volume
```

`fly volumes list --app "$app"` shows what is still billed after the first.

## History

With a [Neon](https://neon.com) database, the proxy keeps a row for every call that has the key, in a
table `calls`: when it started, the method, its gRPC status, how long it took, the bytes each way, and
what Bazel says about it (tool and version, invocation, action id, mnemonic, target, configuration), and
the `x-grotz-client` header. So
**the targets and action ids of every project that builds here go to Neon.** Calls without the key and
Fly's health checks aren't kept.

To turn it on, create a Neon project and hand its address to Fly without printing it:

```bash
printf 'DATABASE_URL=%s\n' "$(neonctl connection-string --project-id YOUR_PROJECT)" |
  fly secrets import --app "$app"
```

Without `DATABASE_URL` nothing is recorded and nothing changes. The proxy never waits for the
history: when it falls behind, calls go unrecorded, and when Neon fails, a batch is tried three times
and then dropped, with one line in the log. A process outside the proxy's network namespace sends
rows every 5 seconds or every 500 rows, and the last ones when the machine goes to sleep.
So Neon's compute wakes only while the machine is awake, and sleeps again after its own idle time
(5 minutes by default).

Builds, with cache hits (status 0) and misses (status 5):

```sql
select invocation, min(at) as started, count(*) as calls,
  count(*) filter (where method like '%/GetActionResult' and status = 0) as hits,
  count(*) filter (where method like '%/GetActionResult' and status = 5) as misses
from calls group by invocation order by started desc limit 20;
```

Who uses it, by repository and kind of client (`client` is `owner/repo/kind`; calls without the header
have none). Awake minutes are the minutes in which the client made a call, not the machine's own time:

```sql
select split_part(client, '/', 1) || '/' || split_part(client, '/', 2) as repository,
  nullif(split_part(client, '/', 3), '') as kind,
  count(*) as calls, sum(bytes_out) as bytes_out,
  count(distinct date_trunc('minute', at)) as active_minutes
from calls group by 1, 2 order by bytes_out desc;
```

The column `client` was added later: older rows have none, and the proxy adds it to an existing table
by itself.

The slowest actions, by mnemonic:

```sql
select mnemonic, count(*), percentile_cont(0.5) within group (order by millis) as median_ms, max(millis)
from calls where method like '%/Execution/Execute' group by mnemonic order by max(millis) desc;
```

## What is and isn't isolated

**Whoever has the key can run any program on the machine.** That is what remote execution is. Each
action runs as its own unprivileged user, with no network, no way to the machine's host (vsock), no view
of other processes, Valkey or the key, and its own `/tmp`. Not isolated:

- All actions share one Linux kernel and one user. A kernel exploit gets everything.
- An action can read the whole cache, so every project's sources and outputs, and every file in the image
  that isn't kept from ordinary users.
- Whoever has the key can store a wrong result that others then use. Don't give it to pull requests
  from strangers. For your own lanes and pull requests, [only CI on `main` and the owner's laptop
  write](https://github.com/tinkworks/grotz/issues/15); see "Who writes results" above.
- CPU and memory aren't limited. An action can slow the others down or make them run out of memory.

To change the key, import a new one with the line above, without `--stage`.

## Against BuildBuddy

- No results pages and no CI runner. Leave out the `--bes_*` flags.
- 16 cores, not 80 or more at once.
- The first call after a sleep waits for the machine.
- Actions have no network, and a limit of 10 minutes (tests: their own, up to an hour). They can't run
  32-bit programs or use io_uring.
- Outputs are files and directories: links arrive as copies of what they lead to. An action fails if it
  leaves something that can't arrive: a FIFO or socket, links in a circle, or a link out of its directory
  to anything but a readable file. A test's `TEST_TMPDIR` is exempt.
- The cache starts empty after a crash, a start that failed, a stop that couldn't save it (a full
  volume) or a deploy that changes the system packages, Buildfarm, its settings or the sandbox.
  Buildfarm doesn't check its files for damage, and the compiler isn't part of an action's key.
- A full cache drops the files used longest ago. An action whose input it drops while the action waits
  fails at once with the error that makes Bazel upload the input again and retry.

## Measured

On Fly, 2026-12-15, `iad`, `performance-16x` / 32 GB (16 cores), image at `06edc0c`. Median of 3 runs per row.

| | median (range) | command |
| --- | --- | --- |
| Stopped machine to the first accepted call | 6.0 s (5.5–6.4 s) | stop the machine, then POST `Capabilities/GetCapabilities` with the key (gRPC framing as in `test/smoke.sh`) |
| [rust-build](https://github.com/tinkworks/rust-build) at 2bf786f, `//crates/rb-core:unit`, cold output base (first build after wake) | 110 s | `bazel clean --expunge && bazel test --config=rbe //crates/rb-core:unit` |
| [rust-build](https://github.com/tinkworks/rust-build) at 2bf786f, `//...`, first full run after that | 139 s | `bazel test --config=rbe //...` |
| [rust-build](https://github.com/tinkworks/rust-build) at 2bf786f, `//...`, nothing changed | 0.8 s | `bazel test --config=rbe //...` |
| [rust-build](https://github.com/tinkworks/rust-build) at 2bf786f, `//...`, one line changed in a leaf crate | 16 s | change one line in `crates/rb-core/src/random.rs`, `bazel test --config=rbe //...`, restore |

Notes: the cold and first-full rows include the machine wake (the machine was stopped). No-op and one-line ran with the machine already awake. Bazel reported critical path 75.5 s / 136.1 s / 0.0 s / 15.2 s and remote actions/cache hits 117/19, 357/19, 0/16 (action cache), 21/0 for those four rows. During the cold build `fly logs` showed no `expireEntry ... waiting` line (#18).

mek's first cold `bazel test --config=rbe //...` ran 1963 s and failed (rc=34): the cache reached its 35 GB cap, 45 inputs were evicted mid-fetch, input-fetch deadlines expired, and 5 targets ended `Internal: Error creating exec dir` (#11, #18). The second run on a new output base took 109 s with most actions already in the cache; no-op and one-line ran after it.

On 13 December 2026 in Docker on an Apple M3 Max (arm64), limited to 4 CPUs and 8 GB, with the Mac busy (load average 50 to 100):

| | | |
| --- | --- | --- |
| `docker start` to the first accepted call, empty cache | 1.1 to 3.4 s | `GetCapabilities`, with curl |
| The same after a stop, with a cache | 0.9 to 2.8 s | |
| Memory at idle | 273 MiB | `docker stats` |
| [rust-build](https://github.com/tinkworks/rust-build) at 1e3f456, one crate, nothing cached | 31 and 40 s, 877 MiB at most | `bazel test //crates/rb-core:unit` |
| All of it, with that crate cached | 61 s, 1.6 GiB at most | `bazel test //...` |
| One crate, all cached, after `bazel clean` | 1.4 s | `bazel test //crates/rb-core:unit` |

With `--jobs=80 --remote_download_minimal` and the `linux_arm64` platform and `ubuntu_gcc_arm64` toolchain.
Memory is without the file cache. On Fly the machine's start is included in the cold rows above.

### Measure your own

`test/measure.sh [--config fly] CHECKOUT [LEAF_SOURCE_FILE]` times a cold build (nothing in Bazel's output
base, the remote cache still used), a build with nothing changed and a build after one line of the leaf
file changed, and prints a row for the table below. It restores the file. Run it after a build of the same
commit has filled the cache. `--dry-run` prints the commands. Projects that name their grotz config `rbe`
(rust-build, mek, waaagh) need `--config rbe`.

| repo | date | cold | no-op | one-line | critical path | remote actions / cache hits |
| --- | --- | --- | --- | --- | --- | --- |
| [rust-build](https://github.com/tinkworks/rust-build) @ 2bf786f | 2026-12-15 | 110 s (`//crates/rb-core:unit`, cold output base, after wake) | 0.8 s (`//...`) | 16 s (`//...`, one line in `rb-core`) | 75.5 s / 0.0 s / 15.2 s | 117 remote / 19 cache hits; 16 action cache hits; 21 remote / 0 cache hits |
| [mek](https://github.com/tinkworks/mek) @ 925a495 | 2026-12-15 | 109 s (`//...`, retry after the failed cold; 1093 action cache hits, 14 remote) — see note | 0.7 s (`//...`) | 23 s (`//...`, one line in `mek-core`) | 99.6 s / 0.0 s / 22.0 s | 14 remote / 1093 action cache hits; 14 action cache hits; 29 remote / 0 cache hits |
| [waaagh](https://github.com/tinkworks/waaagh) @ 5dcadf1 | 2026-12-15 | 100 s (`//...`, cold output base) | 0.7 s (`//...`) | 11 s (`//...`, one line in `waaagh-core`) | 70.6 s / 0.0 s / 10.3 s | 299 remote / 146 cache hits; 10 action cache hits; 17 remote / 0 cache hits |

## Run it here

```bash
docker build --tag grotz .
export GROTZ_KEY=$(openssl rand -hex 32)
docker run --detach --name grotz --privileged --env GROTZ_KEY --volume data:/data \
  --publish 127.0.0.1:8080:8080 --stop-timeout 120 grotz
test/smoke.sh grpc://localhost:8080        # on an ARM machine: ... arm64
test/stops.sh grotz                        # the same; stops and restarts a container of its own
test/evicted.sh grotz                      # the same; an input the cache drops before its action runs
```

## License

[FSL-1.1-ALv2](LICENSE-FSL.md), the Functional Source License: the source is available, and no competing commercial service is allowed for two years, after which each release becomes Apache-2.0.
