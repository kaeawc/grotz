#!/bin/bash
# The executor role: a main machine (ROLE unset: Valkey, server, CAS worker, proxy) and an executor
# machine (ROLE=executor: an execution-only worker using the main machine's server, Valkey and CAS
# over the proxy's private link). Actions run on the executor and their outputs must land in the
# main worker's cache before the result is reported. Needs Docker and bazelisk (as `bazel`).
#
#   test/executor-role.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
net=grotz-role-net
subnet=172.28.0.0/16
main=grotz-role-main
executor=grotz-role-executor
small=grotz-role-small
# The executor's /data is a volume, as on Fly, so that its cache can outlive a stop.
volume=grotz-role-executor-data
port=8091
work=$(mktemp -d)
project=$(cd "$(dirname "$0")/project" && pwd)
key=$(openssl rand -hex 32)

cleanup() {
  for c in "$small" "$executor" "$main"; do docker rm --force "$c" > /dev/null 2>&1 || true; done
  docker network rm "$net" > /dev/null 2>&1 || true
  docker volume rm "$volume" > /dev/null 2>&1 || true
  for base in "$work"/base*; do
    if [[ -d $base ]]; then (cd "$project" && bazel --output_base="$base" shutdown) > /dev/null 2>&1 || true; fi
  done
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

# log CONTAINER TEXT: waits until TEXT is in the container's log.
log() {
  local text
  for _ in {1..240}; do
    text=$(docker logs "$1" 2>&1)
    if grep -q "$2" <<< "$text"; then return 0; fi
    sleep 0.5
  done
  tail -30 <<< "$text" >&2
  fail "$1: '$2' never appeared"
}
fail() {
  echo "FAILED: $*" >&2
  exit 1
}

docker network create --subnet "$subnet" "$net" > /dev/null 2> /dev/null || true
# The main machine. The private link listens on every address of this test network, and allows it.
docker run --detach --name "$main" --privileged --network "$net" --tmpfs /data:size=2g \
  --env "GROTZ_KEY=$key" \
  --env PRIVATE_PORTS=8980,8981,6379 --env PRIVATE_ALLOW="$subnet" --env PRIVATE_BIND=0.0.0.0 \
  --publish "127.0.0.1:$port:8080" --stop-timeout 120 "$image" > /dev/null
log "$main" '^start: ready'
image_id=$(docker exec "$main" sha256sum /etc/image-id | cut -d' ' -f1)
# The executor: no cache of its own that matters, and it reaches the main machine by name.
docker volume rm "$volume" > /dev/null 2>&1 || true
docker run --detach --name "$executor" --privileged --network "$net" --mount "type=volume,src=$volume,dst=/data" \
  --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME="$executor" --env "GROTZ_KEY=$key" \
  --env MAIN_IMAGE_ID="$image_id" --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 \
  "$image" > /dev/null
log "$executor" 'initialized'
for _ in {1..120}; do
  if [[ -n $(docker exec "$main" valkey-cli -h 127.0.0.1 hget Workers_execute "$executor:8982") ]]; then break; fi
  sleep 0.5
done
[[ -n $(docker exec "$main" valkey-cli -h 127.0.0.1 hget Workers_execute "$executor:8982") ]] ||
  fail "the executor did not register"
# An old image must refuse to run.
if docker run --rm --network "$net" --env ROLE=executor --env MAIN_HOST="$main" \
  --env EXECUTOR_NAME=x --env MAIN_IMAGE_ID=not-this-image "$image" 2> "$work/old.log"; then
  fail "an executor with another image id did not refuse"
fi
grep -q 'refusing' "$work/old.log" || { cat "$work/old.log" >&2; fail "an executor with another image id did not refuse"; }
# So must one whose disk can't hold the default 10 GB cache and room for actions.
if timeout 120 docker run --rm --name "$small" --network "$net" --tmpfs /data:size=1g --env ROLE=executor \
  --env MAIN_HOST="$main" --env EXECUTOR_NAME=y --env MAIN_IMAGE_ID="$image_id" --env "GROTZ_KEY=$key" \
  "$image" 2> "$work/small.log"; then
  fail "an executor with too little disk did not refuse"
fi
grep -q 'need more' "$work/small.log" || { cat "$work/small.log" >&2; fail "an executor with too little disk did not refuse"; }

# remote BASE COMMAND ARGS...: Bazel in test/project against the main machine.
remote() {
  local base=$1 cmd=$2
  shift 2
  (cd "$project" && bazel --output_base="$work/$base" "$cmd" --config="$arch" \
    --remote_executor="grpc://localhost:$port" --remote_header="x-grotz-key=$key" "$@")
}

# executed: how many actions the executor has finished, from its worker metrics.
executed() {
  docker exec "$executor" bash -c 'exec 3<> /dev/tcp/127.0.0.1/9090
    printf "GET /metrics HTTP/1.0\r\n\r\n" >&3; cat <&3' 2> /dev/null |
    awk '/^execution_time_ms_count/ { n += $2 } END { print n + 0 }'
}

# The main worker executes too, so a build may run nothing on the executor. Build new actions
# (a salt changes their keys) until the executor has run some: those are the ones whose outputs
# must be written through.
remote base1 test //:greeting_test --action_env=GROTZ_SALT=0 > "$work/t1.log" 2>&1 || { cat "$work/t1.log" >&2; fail "the first build failed"; }
grep -q 'PASSED' "$work/t1.log" || fail "the first build did not run the test"
salt=0
while [[ $(executed) -eq 0 && $salt -lt 10 ]]; do
  salt=$((salt + 1))
  remote base1 test //:greeting_test --action_env=GROTZ_SALT=$salt > "$work/t1.log" 2>&1 ||
    { cat "$work/t1.log" >&2; fail "build $salt failed"; }
done
[[ $(executed) -gt 0 ]] || fail "no action ran on the executor in 11 builds"
# The executor finds the main worker by the name it registered in Valkey (127.0.0.1:8981); that
# must reach the main machine from the executor too (start-executor.sh), or writes go nowhere.
# (Read the log whole first: grep -q would end the pipe early, and pipefail call that no match.)
executor_log=$(docker logs "$executor" 2>&1)
if grep -q 'error uploading outputs' <<< "$executor_log"; then
  grep -A12 'error uploading outputs' <<< "$executor_log" | tail -20 >&2
  fail "the executor could not write its outputs to the main worker"
fi
# Outputs were written through to the main worker: it has cache files for them.
[[ -n $(docker exec "$main" find /data/worker/cache -type f -print -quit) ]] || fail "the main cache is empty"
# The executor has them in its read-through cache.
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] || fail "the executor cache is empty"

# Stop the executor: a new output base still gets the results from the main machine.
docker stop --time 120 "$executor" > /dev/null
grep -q 'stopped, cache kept' <<< "$(docker logs "$executor" 2>&1)" ||
  { docker logs "$executor" 2>&1 | tail -20 >&2; fail "the executor's orderly stop did not mark its cache whole"; }
remote base2 test //:greeting_test --action_env=GROTZ_SALT=$salt > "$work/t2.log" 2>&1 || { cat "$work/t2.log" >&2; fail "the build without the executor failed"; }
grep -q 'remote cache hit' "$work/t2.log" || fail "the second build did not hit the remote cache"

# Start it again: it keeps the cache of its orderly stop.
docker start "$executor" > /dev/null
log "$executor" 'kept the cache of the last orderly stop'
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] || fail "the executor's kept cache is empty"

# It answers a wake request with the key, and only with it (proxy awake, which Fly's proxy starts
# the machine for).
wake_status() {
  docker exec "$executor" bash -c 'exec 3<> /dev/tcp/127.0.0.1/8080
    printf "POST /wake HTTP/1.0\r\nx-grotz-key: %s\r\n\r\n" "$1" >&3; head -1 <&3' _ "$1" | tr -d '\r'
}
[[ $(wake_status "$key") == *' 204 '* ]] || fail "the executor refused a wake with the key: $(wake_status "$key")"
[[ $(wake_status "$(printf '%064d' 0)") == *' 401 '* ]] || fail "the executor took a wake with a wrong key"
# With nothing to do, it stops itself in order, so that the machine stops.
docker rm --force "$executor" > /dev/null
docker run --detach --name "$executor" --privileged --network "$net" --mount "type=volume,src=$volume,dst=/data" \
  --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME="$executor" --env "GROTZ_KEY=$key" \
  --env MAIN_IMAGE_ID="$image_id" --env CACHE_BYTES=268435456 --env EXEC_SPACE_BYTES=268435456 \
  --env EXECUTOR_IDLE_MINUTES=1 "$image" > /dev/null
[[ $(timeout 240 docker wait "$executor") == 0 ]] ||
  { docker logs "$executor" 2>&1 | tail -20 >&2; fail "the idle executor did not stop by itself with 0"; }
idle_log=$(docker logs "$executor" 2>&1)
if ! grep -q 'idle for 1m0s' <<< "$idle_log" || ! grep -q 'stopped, cache kept' <<< "$idle_log"; then
  tail -20 <<< "$idle_log" >&2
  fail "the idle executor did not stop in order"
fi

echo "ok: executor registered, old image and small disk refused, actions ran and wrote through, results kept without the executor, its cache kept across an orderly stop, woken with the key only, stopped itself when idle"
