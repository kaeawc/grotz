#!/bin/bash
# An input that leaves the cache after Bazel has found it there and before the worker fetches it: the
# action must fail at once with the error that makes Bazel upload the input again, and then run, not
# wait until the build gives up. Needs Docker and bazelisk (as `bazel`).
#
#   test/evicted.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-evicted
gate=/opt/evicted-gate # the gate actions end when this is there
# More than the worker takes (see below), so that some always wait in the queue.
gates=16
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
export GROTZ_KEY
tmp=$(mktemp -d)
remove() {
  docker rm --force "$name" > /dev/null 2>&1 || true
  rm -rf evict
}
cleanup() {
  remove
  for base in a b; do bazel --output_base="$tmp/$base" shutdown 2> /dev/null || true; done
  chmod -R u+w "$tmp" 2> /dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$tmp/rc"

fail() {
  cat "$tmp/log" >&2 || true
  docker logs "$name" 2>&1 | grep -E 'WARNING|SEVERE|start: ' | cut -c1-300 | tail -30 >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
# count MESSAGE: how often it is in the log.
count() { docker logs "$name" 2>&1 | grep -c "$1" || true; }
# queued TARGET: how many actions of TARGET wait in Buildfarm's queue, where no worker has taken them
# and nothing holds their inputs. An entry is a protocol buffer in base 64 that names its target.
queued() {
  # shellcheck disable=SC2016 # expanded in the container
  docker exec "$name" sh -c 'valkey-cli -h 127.0.0.1 lrange "{}cpu" 0 -1 |
    while read -r entry; do echo "$entry" | base64 -d; echo; done' | grep -ac "$1" || true
}
# cached DIGEST: the worker has the blob.
cached() { [[ -n $(docker exec "$name" find /data/worker/cache -name "$1*" -print -quit) ]]; }
# bazel_in BASE COMMAND ARGS...: BASE names a Bazel server of its own, so that one doesn't wait for
# another; - is the usual one.
bazel_in() {
  local base=()
  if [[ $1 != - ]]; then base=(--output_base="$tmp/$1"); fi
  bazel ${base[@]+"${base[@]}"} --bazelrc="$tmp/rc" "${@:2}"
}
remote() {
  bazel_in "$1" build --config="$arch" --remote_executor=grpc://localhost:8082 "${@:2}"
}

remove
# One core, so the worker runs one action at a time. While it runs, the worker fetches the inputs of
# at most 8 more (inputFetchStageWidth), and once one of those waits for the core it takes no more from
# the queue. A volume of 100 MiB, of which the cache keeps 70%: 73.4 MB.
docker run --detach --name "$name" --privileged --env GROTZ_KEY --cpuset-cpus=0 \
  --tmpfs /data:size=100m --publish 127.0.0.1:8082:8080 "$image" > /dev/null
for _ in {1..240}; do
  if [[ $(count "^start: ready") -gt 0 ]]; then break; fi
  sleep 0.5
done
[[ $(count "^start: ready") -gt 0 ]] || fail "not ready"

# The package is made here, and gone at the end: x and the gates are new each time.
mkdir evict
head -c 4194304 /dev/urandom > evict/x
x=$(openssl dgst -sha256 -r evict/x | cut -c1-64)
{
  echo 'genrule(name = "x_only", srcs = ["x"], outs = ["x_only.txt"], cmd = "wc -c < $< > $@", tags = ["manual"])'
  echo 'genrule(name = "uses_x", srcs = ["x"], outs = ["uses_x.txt"], cmd = "cat $< > /dev/null && date > $@", tags = ["manual"])'
  for ((i = 0; i < gates; i++)); do
    echo "genrule(name = \"gate$i\", outs = [\"gate$i.txt\"], cmd = \"until [ -e $gate ]; do sleep 0.2; done; echo $i $RANDOM > \$@\", tags = [\"manual\"])"
  done
  # Built here, not there; only its output goes into the cache. With x, more than the cache holds.
  echo 'genrule(name = "filler", outs = ["filler.bin"], cmd = "head -c 71000000 /dev/urandom > $@", tags = ["manual"])'
} > evict/BUILD.bazel

remote a //evict:x_only > "$tmp/log" 2>&1 || fail "x wasn't uploaded"
cached "$x" || fail "x isn't where the worker keeps its files"
# The gates hold the core until the test opens them, so the worker takes nothing more from the queue.
# All are sent at once: --jobs is the number of cores here by default, 4 on a CI runner.
targets=()
for ((i = 0; i < gates; i++)); do targets+=("//evict:gate$i"); done
remote - --jobs="$gates" "${targets[@]}" > /dev/null 2>&1 &
gating=$!
for _ in {1..240}; do
  if [[ $(queued //evict:gate) -gt 0 ]] && docker exec "$name" pgrep -f "until \[ -e $gate" > /dev/null; then break; fi
  sleep 0.5
done
[[ $(queued //evict:gate) -gt 0 ]] || fail "the gates didn't fill the worker"
# Bazel finds x in the cache, and the action waits in the queue behind the gates, where nothing holds x.
remote a //evict:uses_x > "$tmp/log" 2>&1 &
build=$!
for _ in {1..240}; do
  if [[ $(queued //evict:uses_x) -gt 0 ]]; then break; fi
  sleep 0.5
done
[[ $(queued //evict:uses_x) -gt 0 ]] || fail "the action that uses x didn't reach the queue"
# The cache drops x to make room for the filler, and with it what was used before x: the queued
# gates' QueuedOperations, so those fail at once when the gate opens, and Bazel sends them again. What
# the action that uses x needs came after x, and dropping x is enough.
bazel_in b build --spawn_strategy=local --remote_cache=grpc://localhost:8082 //evict:filler \
  > "$tmp/filler" 2>&1 || {
  cat "$tmp/filler" >&2
  fail "the filler wasn't built"
}
# If x is still there, or the worker took the action before x was gone, nothing would be tested.
if cached "$x"; then fail "x was still in the cache"; fi
[[ $(queued //evict:uses_x) -gt 0 ]] || fail "the worker took the action that uses x too early"

start=$SECONDS
docker exec "$name" touch "$gate"
status=0
wait $build || status=$?
took=$((SECONDS - start))
wait $gating || true

[[ $(count "error downloading $x/4194304") -gt 0 ]] || fail "the worker never missed x"
[[ $status == 0 ]] || fail "the action that lost x failed"
# A stall waits for the worker's deadline and Buildfarm's requeues.
[[ $took -lt 150 ]] || fail "the action that lost x took $took s"
echo "ok: an evicted input, $took s after the gates opened"
echo "PASSED"
