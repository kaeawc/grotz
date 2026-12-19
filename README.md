# grotz

[Buildfarm](https://github.com/buildfarm/buildfarm), a remote cache and remote execution for Bazel,
on one [Fly.io](https://fly.io) machine that sleeps when nobody builds. For one person's projects.

One image holds Valkey (Buildfarm's Redis), the Buildfarm server, one worker (Ubuntu 24.04, GCC 13, git, curl) and a small proxy.
Buildfarm can't check who is connecting, so the proxy does: every call needs a key. The machine stops
after 10 minutes without a call that has it, and the next call starts it again. The cache is on a
volume and stays.

## What it costs

[Fly's prices](https://fly.io/pricing.md) in Virginia on 13 December 2026, for a month with 40 hours awake:

| | | |
| --- | --- | --- |
| Machine, performance-16x, 32 GB | 40 h × $0.7332 | $29.33 |
| Volume | 145 GB × $0.15 | $21.75 |
| Image while asleep | 1.4 GB × $0.15 | $0.21 |
| Outgoing traffic | 10 GB × $0.02 | $0.20 |
| | | **$51.49** |

Asleep all month it is $21.96. A single build costs at least 10 minutes awake, 12 cents. History in
Neon from 13–15 December 2026: 18.8 hours awake over three active days (6.27 hours per active day;
12.98 hours on the busiest day). Projected from that real usage, 30 days is about 188 hours awake:
$137.92 machine + $21.75 volume + $0.21 image + ~$0.20 traffic ≈ **$160 a month** (the 40-hour table's
total is $51.49). Per hour awake the machine is $0.7332. If something keeps it awake all month, the
machine is 730 h × $0.7332 = $535.24, so set a spending alert.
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

There are no releases or version tags. Deploying `main`'s image with `deploy.yml` is the artifact; run
that workflow again after a merge to ship it, and sibling repositories pick it up through the app's
address and key (nothing to migrate).

In the project's `.bazelrc`:

```
build:fly --extra_execution_platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --extra_toolchains=@toolchains_buildbuddy//toolchains/cc:ubuntu_gcc_x86_64
build:fly --platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --jobs=8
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
./tenant.sh destroy acme --yes    # removes the app and its volume, and its executors
./tenant.sh executors acme 2      # two executor machines that wake when actions queue
```

`create` makes `grotz-<12 random hex digits>`, allocates the shared IPv4, stages `GROTZ_KEY` and runs
`fly deploy` from this copy of the repository; the volume comes from `[mounts]` and `primary_region` in
`fly.toml`. It refuses a tenant that exists. The name and key go to stdout only; what `fly` prints is shown
only if a step fails, with both blotted out. The tenant, its app and key are kept in
`$GROTZ_TENANT_DIR` (default `~/.config/grotz/tenants`), one file for each, mode 600. Set `GROTZ_FLY_ORG` to create
apps in an organization. `--dry-run` before the subcommand prints the `fly` commands, with the key
blotted out, and changes nothing.

`executors TENANT COUNT` gives a tenant 0 to `GROTZ_MAX_EXECUTORS` (2) executor machines, each its own app
named `grotz-exec-<12 hex digits>` with a 40 GB volume, a private flycast address and no public one (see
"A second machine"). It creates or destroys apps to reach the count, deploys each on the image the
tenant's machine runs, and sets that machine's `PRIVATE_PORTS`, `PRIVATE_ALLOW` and `EXECUTORS` as
secrets, which outlive its deploys. An executor refuses to run on another image than the tenant's
machine, so run it again after every deploy of the tenant. It reads the image id over `fly ssh`, so it
wakes the tenant's machine, and it needs `jq`. Executor names are kept in the tenant's file.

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

Queue wait is in `queue_ms` on each `/Execution/Execute` row: the proxy reads the final
`ExecuteResponse.result.execution_metadata` (`worker_start_timestamp` minus `queued_timestamp`) from
the action's response stream, so queue wait can be read per repository (`client`). Older rows and
calls whose response was too large to inspect have none:

```sql
select split_part(client, '/', 1) || '/' || split_part(client, '/', 2) as repository,
  count(*) as actions, round(avg(queue_ms)) as mean_queue_ms,
  round(percentile_cont(0.5) within group (order by queue_ms)::numeric) as p50_queue_ms,
  round(percentile_cont(0.95) within group (order by queue_ms)::numeric) as p95_queue_ms
from calls
where method like '%Execution/Execute' and queue_ms is not null
group by 1 order by actions desc;
```

## Metrics

Buildfarm serves Prometheus metrics inside the machine, and the proxy forwards them to callers with the
key (a scrape counts as activity, so it keeps the machine awake like a call):

```bash
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/metrics"         # server
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/metrics/worker"  # worker
```

- **Queue wait:** `queued_time_s` histogram (seconds from an action's `queued_timestamp` to its
  `worker_start_timestamp`), `queue_size{queue_name="cpu"}`, `dispatched_operations_size`,
  `pre_queue_size`, `operations_stage_load`.
- **Per repository:** server gRPC metrics carry `x_grotz_client` from the `x-grotz-client` header
  (`grpc_server_handled_total`, `grpc_server_handling_seconds_*`).
- **Worker execution and cache:** `execution_time_ms`, `input_fetch_time_ms`, `execution_slot_usage`,
  `input_fetch_slot_usage`, `cas_size`, `cas_entry_count`, `cas_ttl_s`.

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

### A second machine

`ROLE=executor` runs an execution-only worker on another machine, using this one's server, Valkey and
CAS. The main machine's proxy opens a few extra ports on its private (6PN) address and forwards each
connection to the same port on loopback inside, where the service listens: `PRIVATE_PORTS=8980,8981,6379`
(server, worker CAS and Valkey), and only addresses in `PRIVATE_ALLOW` (IPs or CIDRs) are let in; every
other connection is closed. The executor reaches them by the main machine's private name
(`<app>.internal`), and its own worker address is given back as `EXECUTOR_NAME`. The main worker is
registered in Valkey as `127.0.0.1:8981`, the name Buildfarm gives the executor for writing outputs
back, so on the executor `proxy forward` sends that address to the main machine's `8981`. Its cache
(`CACHE_BYTES`, 30 GB) is on a 40 GB volume and kept only across orderly stops, and it refuses to start
unless the cache and `EXEC_SPACE_BYTES` (4 GB) for actions fit in `/data`. It refuses to start
unless `MAIN_IMAGE_ID` matches its own image id, since actions don't name the compiler. The executor
runs its worker outside the network namespace (it must reach this machine), but each action still runs
in the sandbox's own namespaces, which have no network. `test/executor-role.sh` runs both roles locally.

Executors wake on demand. Name them on the main machine, in waking order, as
`EXECUTORS=<executor app>.flycast,...`. Every 2 seconds the main machine's proxy reads Buildfarm's queue;
once actions have waited 10 seconds it wakes the first executor, after each further 30 seconds of
queueing one more, and it asks again each minute while they queue. It can't reach the executors from its
network namespace, so `proxy wake`, a process outside it that holds only the key and the names, sends each
a POST to `http://<app>.flycast:8080/wake` with the key. Fly's proxy starts a stopped machine when that
arrives (`[[services]]` in `fly-executor.toml.in`), so no Fly API token is on a machine that runs actions.
An executor takes a wake request only with the key (`GROTZ_KEY`, the main machine's), but Fly starts the
machine for any connection from the organization's private network, so a machine without the key can
make it run for its idle wait, never longer. It stops itself in order once no action has fetched inputs,
run or written outputs for a while. The while is learned for each repository: the main
machine sees each repository's builds (`x-grotz-client` and Bazel's invocation id) and the gaps between
them, and each wake asks for the 75th percentile of the last 20 gaps plus a minute, for the
repositories building at that moment. Builds that usually come more than 15 minutes apart get the
least, 1 minute, because waking again costs a few seconds and waiting costs the machine's hour. A
repository with fewer than 3 gaps, or calls without the header, get `EXECUTOR_IDLE_MINUTES` (5). The executor app needs a private
flycast address (`fly ips allocate-v6 --private`) and no public one. The main machine stays awake while a
build runs, since Bazel's calls are open, and keeps executing actions itself.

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

Fly measurements on 2026-12-15, `iad`, `performance-16x` / 32 GB (16 cores), 100 GB volume, with the
machine awake. Each row is the median of 3 runs of `test/measure.sh` (a cold build has a fresh local
Bazel output base and the remote cache still in use; then a no-op build and a one-line change in the
leaf crate):

| repo | commit | cold | no-op | one-line | critical path (cold / no-op / one-line) | remote actions / cache hits (cold / no-op / one-line) | command |
| --- | --- | --- | --- | --- | --- | --- | --- |
| [rust-build](https://github.com/tinkworks/rust-build) | 2bf786f | 22 s (21–22) | 0.5 s (0–1) | 14 s (13–15) | 3.3 s / 0.01 s / 13.3 s | 0/512; 0/0; 21/0 | `test/measure.sh --config rbe CHECKOUT crates/rb-core/src/random.rs` |
| [mek](https://github.com/tinkworks/mek) | 925a495 | 200 s (28–413) | 1 s (1–2) | 55 s (24–96) | 139.0 s / 0.01 s / 53.9 s | 281/427; 0/0; 23/0 | `test/measure.sh --config fly CHECKOUT crates/mek-core/src/lib.rs` |
| [waaagh](https://github.com/tinkworks/waaagh) | 5dcadf1 | 29 s (24–48) | 1 s (0–1) | 10 s (10–10) | 4.0 s / 0.00 s / 9.9 s | 0/445; 0/0; 17/0 | `test/measure.sh --config rbe CHECKOUT crates/waaagh-core/src/lib.rs` |

The cold column ranges because the remote cache was still warming for some rows: mek's 3 cold runs were
413, 200 and 28 s (cache hits 650, 427 and 708 of ~1100 actions); waaagh's were 48, 24 and 29 s;
rust-build's were 22, 22 and 21 s. mek's one-line runs were 24, 96 and 55 s under other builds on the
same machine. On the 50 GB volume a cold mek run had failed after 1963 s at the 35 GB cache cap
(5 targets `Internal: Error creating exec dir`, see #11); with 100 GB the cache cap was 70 GB. The
volume is now 145 GB, so the cap is about 100 GB.

From a stopped machine, time to the first accepted call was 6.0 s median (5.5–6.4 s, 3 runs): stop the
machine, then POST `Capabilities/GetCapabilities` with the key (gRPC framing as in `test/smoke.sh`).
The first build after wake, with an empty cache: rust-build `//crates/rb-core:unit` 110 s (critical
path 75.5 s, 117 remote / 19 cache hits), full `//...` 139 s (136.1 s, 357/19); waaagh full `//...`
100 s (70.6 s, 299/146). No `expireEntry ... waiting` line in `fly logs` during those cold builds (#18).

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
test/executor.sh grotz                     # the same; a CAS-only worker and an execution-only worker
test/executor-role.sh grotz                # the same; ROLE=executor on its own machine, over the private link
```

## License

[FSL-1.1-ALv2](LICENSE-FSL.md), the Functional Source License: the source is available, and no competing commercial service is allowed for two years, after which each release becomes Apache-2.0.
