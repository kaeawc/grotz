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
# One core, so one action runs at a time and the others wait their turn. A volume of 100 MiB, of which
# the cache keeps 70%: 73.4 MB.
docker run --detach --name "$name" --privileged --env GROTZ_KEY --cpuset-cpus=0 \
  --tmpfs /data:size=100m --publish 127.0.0.1:8082:8080 "$image" > /dev/null
for _ in {1..240}; do
  if [[ $(count "^start: ready") -gt 0 ]]; then break; fi
  sleep 0.5
done
[[ $(count "^start: ready") -gt 0 ]] || fail "not ready"

# The package is made here, and gone at the end: x is new each time.
mkdir evict
head -c 4194304 /dev/urandom > evict/x
x=$(openssl dgst -sha256 -r evict/x | cut -c1-64)
{
  echo 'genrule(name = "x_only", srcs = ["x"], outs = ["x_only.txt"], cmd = "wc -c < $< > $@", tags = ["manual"])'
  echo 'genrule(name = "uses_x", srcs = ["x"], outs = ["uses_x.txt"], cmd = "cat $< > /dev/null && date > $@", tags = ["manual"])'
  for i in {0..11}; do
    echo "genrule(name = \"busy$i\", outs = [\"busy$i.txt\"], cmd = \"sleep 20 && echo $i $RANDOM > \$@\", tags = [\"manual\"])"
  done
  # Built here, not there; only its output goes into the cache. With x, more than the cache holds.
  echo 'genrule(name = "filler", outs = ["filler.bin"], cmd = "head -c 71000000 /dev/urandom > $@", tags = ["manual"])'
} > evict/BUILD.bazel

remote a //evict:x_only > "$tmp/log" 2>&1 || fail "x wasn't uploaded"
# 4 minutes of work in front of the worker's only core.
start=$SECONDS
remote - //evict:busy{0..11} > /dev/null 2>&1 &
busy=$!
sleep 8
# Bazel finds x in the cache, and the action waits behind the others.
remote a //evict:uses_x > "$tmp/log" 2>&1 &
build=$!
sleep 12
# The cache drops x, its oldest entry, to make room for the filler.
bazel_in b build --spawn_strategy=local --remote_cache=grpc://localhost:8082 //evict:filler \
  > "$tmp/filler" 2>&1 || {
  cat "$tmp/filler" >&2
  fail "the filler wasn't uploaded"
}
status=0
wait $build || status=$?
took=$((SECONDS - start))
wait $busy || true

# If the worker found x, nothing was tested.
[[ $(count "error downloading $x/4194304") -gt 0 ]] || fail "x was still in the cache"
[[ $status == 0 ]] || fail "the action that lost x failed"
# A stall waits for all the others (240 s) or for the worker's deadline and Buildfarm's requeues.
[[ $took -lt 150 ]] || fail "the action that lost x took $took s"
echo "ok: an evicted input, $took s"
echo "PASSED"
