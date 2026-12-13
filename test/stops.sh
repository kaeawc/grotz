#!/bin/bash
# Checks that the image stops in time, whatever happens, and keeps the cache only when it is whole.
# Needs Docker and bazelisk (as `bazel`).
#
#   test/stops.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
name=grotz-stops
cd "$(dirname "$0")/project"
GROTZ_KEY=$(openssl rand -hex 32)
export GROTZ_KEY
rc=$(mktemp)
remove() {
  docker rm --force "$name" > /dev/null
  docker volume rm --force "$name" > /dev/null
}
trap 'rm -f "$rc"; remove' EXIT
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$rc"

fail() {
  docker logs --timestamps "$name" 2>&1 | grep -A 12 ' start: ' >&2 || true
  docker logs "$name" > "${RUNNER_TEMP:-/tmp}/stops.log" 2>&1 || true # TEMPORARY
  echo "FAILED: $*" >&2
  exit 1
}
run() {
  docker run --detach --name "$name" --privileged --env GROTZ_KEY --publish 127.0.0.1:8081:8080 "$@" "$image" > /dev/null
}
# count MESSAGE: how often it is in the log, which goes on over restarts.
count() { docker logs "$name" 2>&1 | grep -c "$1" || true; }
# ready N: waits until it is ready for the Nth time.
ready() {
  for _ in {1..240}; do
    if [[ $(count '^start: ready') -ge $1 ]]; then return; fi
    sleep 0.5
  done
  fail "not ready"
}
stops() {
  docker stop -t 120 "$name" > /dev/null
  [[ $(docker inspect --format '{{.State.ExitCode}}' "$name") == 0 ]] || fail "$1: didn't end in time"
}

run --tmpfs /data:size=300m
ready 1
docker exec "$name" sh -c 'cat /dev/zero > /data/fill' 2> /dev/null || true # until it is full
stops "a full volume"
[[ $(count 'could not be saved') == 1 ]] || fail "a full volume: it must say that nothing was saved"
remove
echo "ok: a full volume"

run --volume "$name:/data"
ready 1
bazel --bazelrc="$rc" build --config="$arch" --remote_executor=grpc://localhost:8081 //:fifo_and_wait &
until docker exec "$name" pgrep -f '^sleep 500' > /dev/null; do sleep 0.5; done
stops "a running action with a FIFO as its output"
wait $! || true # the build fails without its server
[[ $(count 'cache kept') == 1 ]] || fail "a running action: the cache is lost"
echo "ok: a running action with a FIFO as its output"

for seconds in 0 0.2 0.5 1; do
  docker start "$name" > /dev/null
  sleep "$seconds"
  docker stop -t 120 "$name" > /dev/null
done
before=$(count '^start: ready')
docker start "$name" > /dev/null
ready $((before + 1))
[[ $(count 'the cache starts empty') == 1 ]] || fail "a stop during the start loses the cache"
echo "ok: a stop during the start"

docker kill "$name" > /dev/null
docker start "$name" > /dev/null
ready $((before + 2))
[[ $(count 'the cache starts empty') == 2 ]] || fail "a cache that wasn't saved passes for a whole one"
echo "ok: no stop at all"
echo "PASSED"
