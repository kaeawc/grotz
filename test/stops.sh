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
log=$(mktemp)
remove() {
  docker rm --force "$name" > /dev/null
  docker volume rm --force "$name" > /dev/null
}
trap 'rm -f "$rc" "$log"; remove' EXIT
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$rc"

fail() {
  docker logs --timestamps "$name" 2>&1 | grep -A 12 ' start: ' >&2 || true
  echo "FAILED: $*" >&2
  exit 1
}
run() {
  docker run --detach --name "$name" --privileged --env GROTZ_KEY --publish 127.0.0.1:8081:8080 "$@" "$image" > /dev/null
}
# count MESSAGE: how often it is in the log, which goes on over restarts.
count() { docker logs "$name" 2>&1 | grep -c "$1" || true; }
remote() { bazel --bazelrc="$rc" "$1" --config="$arch" --remote_executor=grpc://localhost:8081 "${@:2}"; }
# Downloads everything, and Bazel compares each file with the digest in its result.
greeting_test() {
  remote clean
  remote test --remote_download_outputs=all //:greeting_test 2>&1 | tee "$log"
}
# ready N: waits until it is ready for the Nth time.
ready() {
  for _ in {1..240}; do
    if [[ $(count '^start: ready') -ge $1 ]]; then return; fi
    sleep 0.5
  done
  fail "not ready"
}
# starts_empty N: starts it. By now it must have started with an empty cache N times.
starts_empty() {
  local before
  before=$(count '^start: ready')
  docker start "$name" > /dev/null
  ready $((before + 1))
  [[ $(count 'the cache starts empty') == "$1" ]]
}
# ends STATUS WHAT: waits until it ends by itself.
ends() {
  for _ in {1..120}; do
    if [[ $(docker inspect --format '{{.State.Status}} {{.State.ExitCode}}' "$name") == "exited $1" ]]; then return; fi
    sleep 0.5
  done
  fail "$2: didn't end with $1"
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
greeting_test
remote build //:fifo_and_wait &
until docker exec "$name" pgrep -f '^sleep 500' > /dev/null; do sleep 0.5; done
stops "a running action with a FIFO as its output"
wait $! || true # the build fails without its server
[[ $(count 'cache kept') == 1 ]] || fail "a running action: the cache is lost"
echo "ok: a running action with a FIFO as its output"

for seconds in 0.1 0.2 0.5 1; do
  docker start "$name" > /dev/null
  sleep "$seconds"
  stops "a stop $seconds s after the start"
done
[[ $(count '^start: ready') -lt 5 ]] || fail "no stop fell into the start"
starts_empty 1 || fail "a stop during the start loses the cache"
greeting_test
grep -Eq 'processes?: .*[0-9]+ remote cache hit' "$log" || fail "a stop during the start: no cache hits"
if grep -Eq 'processes?: (.* )?[0-9]+ remote[,.]' "$log"; then fail "a stop during the start: something ran again"; fi
echo "ok: a stop during the start"

docker kill "$name" > /dev/null
starts_empty 2 || fail "a cache that wasn't saved passes for a whole one"
echo "ok: no stop at all"

# A start that fails because of the cache must not fail again.
stops "before the broken dump"
docker run --rm --volume "$name:/data" --entrypoint truncate "$image" --size=20 /data/redis/dump.rdb
docker start "$name" > /dev/null
ends 1 "a broken dump"
starts_empty 3 || fail "a broken dump is kept"
echo "ok: a broken dump"

stops "before the Buildfarm that doesn't start"
docker start "$name" > /dev/null
docker exec "$name" sh -c 'until pkill -KILL -x java; do sleep 0.01; done' || true # it can end with the container
ends 1 "a Buildfarm that doesn't start"
[[ $(count 'not ready after') == 1 ]] || fail "Buildfarm was killed too late"
starts_empty 4 || fail "the cache of a Buildfarm that doesn't start is kept"
echo "ok: a Buildfarm that doesn't start"
remove

run --volume "$name:/data" --env IDLE_MINUTES=1
ready 1
strangers=0
for _ in {1..80}; do # calls without the key must not keep it awake
  if [[ $(curl -s --max-time 5 -o /dev/null -w '%{http_code}' http://localhost:8081/) == 401 ]]; then
    strangers=$((strangers + 1))
  fi
  sleep 1
done
[[ $strangers -gt 30 ]] || fail "going to sleep: it took no calls"
[[ $(count 'going to sleep') == 1 ]] || fail "going to sleep: calls without the key keep it awake"
ends 0 "going to sleep"
[[ $(count 'going to sleep') == 1 && $(count 'cache kept') == 1 ]] || fail "going to sleep: the cache is lost"
starts_empty 1 || fail "waking up: the cache is lost"
echo "ok: going to sleep and waking up"
echo "PASSED"
