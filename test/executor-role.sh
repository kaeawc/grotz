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
port=8091
work=$(mktemp -d)
project=$(cd "$(dirname "$0")/project" && pwd)
key=$(openssl rand -hex 32)

cleanup() {
  for c in "$executor" "$main"; do docker rm --force "$c" > /dev/null 2>&1 || true; done
  docker network rm "$net" > /dev/null 2>&1 || true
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
docker run --detach --name "$executor" --privileged --network "$net" --tmpfs /data:size=1g \
  --env ROLE=executor --env MAIN_HOST="$main" --env EXECUTOR_NAME="$executor" \
  --env MAIN_IMAGE_ID="$image_id" "$image" > /dev/null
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

# remote BASE COMMAND ARGS...: Bazel in test/project against the main machine.
remote() {
  local base=$1 cmd=$2
  shift 2
  (cd "$project" && bazel --output_base="$work/$base" "$cmd" --config="$arch" \
    --remote_executor="grpc://localhost:$port" --remote_header="x-grotz-key=$key" "$@")
}

remote base1 test //:greeting_test > "$work/t1.log" 2>&1 || { cat "$work/t1.log" >&2; fail "the first build failed"; }
grep -q 'PASSED' "$work/t1.log" || fail "the first build did not run the test"
# Outputs were written through to the main worker: it has cache files for them.
[[ -n $(docker exec "$main" find /data/worker/cache -type f -print -quit) ]] || fail "the main cache is empty"
# The executor has them in its read-through cache.
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] || fail "the executor cache is empty"

# Stop the executor: a new output base still gets the results from the main machine.
docker stop --time 60 "$executor" > /dev/null
remote base2 test //:greeting_test > "$work/t2.log" 2>&1 || { cat "$work/t2.log" >&2; fail "the build without the executor failed"; }
grep -q 'remote cache hit' "$work/t2.log" || fail "the second build did not hit the remote cache"

echo "ok: executor registered, old image refused, actions ran and wrote through, results kept without the executor"
