#!/bin/bash
# Two Buildfarm workers, each in its own container: a CAS-only worker (files on /data) and an
# execution-only worker (local read-through cache, GRPC delegate to the CAS worker). Actions run on
# the execution-only worker. Checks that their outputs arrive in the CAS worker before the result is
# reported, so stopping the executor keeps them (a fresh Bazel output base gets remote cache hits),
# that a fresh empty executor fetches its inputs from the CAS worker, and that an executor killed
# mid-action has its action requeued and finished. Needs Docker and bazelisk (as `bazel`).
#
#   test/executor.sh IMAGE [amd64|arm64]
set -euo pipefail

image=$1
arch=${2:-amd64}
net=grotz-executor-net
server=grotz-executor-server
main=grotz-executor-main
executor=grotz-executor-executor
port=8090
work=$(mktemp -d)
project=$(cd "$(dirname "$0")/project" && pwd)
slow=$project/executor_proto

cleanup() {
  for c in "$executor" "$main" "$server"; do
    docker rm --force "$c" > /dev/null 2>&1 || true
  done
  docker network rm "$net" > /dev/null 2>&1 || true
  for base in "$work"/base*; do
    if [[ -d $base ]]; then
      (cd "$project" && bazel --output_base="$base" shutdown) > /dev/null 2>&1 || true
    fi
  done
  rm -rf "$slow"
  chmod -R u+w "$work" 2> /dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$slow"
cat > "$slow/BUILD.bazel" <<'BZ'
genrule(
    name = "slow",
    outs = ["out.txt"],
    cmd = "sleep 8 && echo done > $@",
)
BZ

fail() {
  for c in "$server" "$main" "$executor"; do
    echo "--- $c" >&2
    docker exec "$c" tail -30 /tmp/worker.log 2> /dev/null >&2 || true
    docker exec "$c" tail -30 /data/logs/server.log 2> /dev/null >&2 || true
  done
  echo "FAILED: $*" >&2
  exit 1
}

# Configurations: the server and Valkey in one container; the main worker is CAS only (it never
# executes); the executor has capabilities.cas: false and a FILESYSTEM cache in front of the main
# worker's GRPC CAS.
common="prometheusPort: 0
defaultActionTimeout: 600
maximumActionTimeout: 3600
backplane:
  redisUri: redis://$server:6379
  queues:
    - name: cpu
      allowUnmatched: true
      properties:
        - name: min-cores
          value: \"*\"
        - name: max-cores
          value: \"*\"
"
cat > "$work/server.yml" <<YAML
${common}server:
  name: shard
  publicName: $server:8980
  bindAddress: 0.0.0.0
  port: 8980
  ensureOutputsPresent: true
  executeKeepaliveAfterSeconds: 20
YAML
worker_common="worker:
  root: /data/worker
  dequeueMatchSettings:
    allowUnmatched: true
  sandboxSettings:
    alwaysUseCgroups: false
  allowBringYourOwnContainer: false
  persistentWorkerActionMnemonicAllowlist: []
"
cat > "$work/main.yml" <<YAML
${common}server:
  name: shard
  publicName: $server:8980
  bindAddress: 0.0.0.0
  port: 8980
${worker_common}  publicName: $main:8981
  port: 8981
  capabilities:
    cas: true
    execution: false
  storages:
    - type: FILESYSTEM
      path: cache
      maxSizePercent: 70
YAML
cat > "$work/executor.yml" <<YAML
${common}server:
  name: shard
  publicName: $server:8980
  bindAddress: 0.0.0.0
  port: 8980
${worker_common}  publicName: $executor:8982
  port: 8982
  executeStageWidth: 2
  inputFetchStageWidth: 2
  reportResultStageWidth: 1
  capabilities:
    cas: false
    execution: true
  storages:
    - type: FILESYSTEM
      path: cache
      maxSizeBytes: 1073741824
    - type: GRPC
      target: $main:8981
  executionPolicies:
    - name: ""
      prioritized: true
      executionWrapper:
        path: /usr/local/bin/sandbox
YAML
chmod 644 "$work"/*.yml

docker network create "$net" > /dev/null 2> /dev/null || true
for c in "$server" "$main" "$executor"; do
  docker rm --force "$c" > /dev/null 2>&1 || true
done
docker run --detach --name "$server" --privileged --network "$net" --tmpfs /data:size=512m \
  --publish "127.0.0.1:$port:8980" --entrypoint /bin/bash "$image" -c 'sleep infinity' > /dev/null
for c in "$main" "$executor"; do
  docker run --detach --name "$c" --privileged --network "$net" --tmpfs /data:size=512m \
    --entrypoint /bin/bash "$image" -c 'sleep infinity' > /dev/null
done
docker cp "$work/server.yml" "$server:/etc/proto-server.yml"
docker cp "$work/main.yml" "$main:/etc/proto-main.yml"
docker cp "$work/executor.yml" "$executor:/etc/proto-executor.yml"
docker exec "$server" bash -c 'install -d -o redis -g redis -m 700 /data/redis && install -d -m 1777 /data/logs'
for c in "$main" "$executor"; do
  docker exec "$c" bash -c 'install -d -o buildfarm -g buildfarm -m 755 /data/worker'
done

docker exec -d "$server" bash -c 'exec setpriv --reuid redis --regid redis --clear-groups valkey-server --bind 0.0.0.0 --dir /data/redis --save "" --appendonly no --maxmemory 512mb --maxmemory-policy volatile-lru > /data/logs/valkey.log 2>&1'
for _ in {1..60}; do
  if docker exec "$server" valkey-cli -h 127.0.0.1 ping > /dev/null 2>&1; then break; fi
  sleep 0.5
done
docker exec "$server" valkey-cli -h 127.0.0.1 ping > /dev/null || fail "Valkey is not answering"
docker exec -d "$server" bash -c 'exec setpriv --reuid buildfarm --regid buildfarm --clear-groups env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8 java -XX:+UseSerialGC -XX:TieredStopAtLevel=1 -Xmx1g -jar /opt/buildfarm-server.jar /etc/proto-server.yml > /data/logs/server.log 2>&1'
for _ in {1..120}; do
  if docker exec "$server" bash -c '(: < /dev/tcp/127.0.0.1/8980) 2> /dev/null'; then break; fi
  sleep 0.5
done
docker exec "$server" bash -c '(: < /dev/tcp/127.0.0.1/8980) 2> /dev/null' || fail "Buildfarm server did not start"

# start_worker NAME CONFIG: starts a worker in container NAME, recording its PID in /tmp/worker.pid.
start_worker() {
  local name=$1 config=$2
  docker exec -d "$name" bash -c 'echo $$ > /tmp/worker.pid; exec setpriv --reuid buildfarm --regid buildfarm --clear-groups env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8 java -XX:+UseSerialGC -XX:TieredStopAtLevel=1 -Xmx1g -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar '"$config"' > /tmp/worker.log 2>&1'
}
# wait_worker HASH HOSTPORT: waits until the worker is in Workers_<HASH> (storage or execute).
wait_worker() {
  local hash=$1 name=$2
  for _ in {1..120}; do
    if [[ -n $(docker exec "$server" valkey-cli -h 127.0.0.1 hget "$hash" "$name") ]]; then return 0; fi
    sleep 0.5
  done
  fail "$name did not register in $hash"
}
start_worker "$main" /etc/proto-main.yml
wait_worker Workers_storage "$main:8981"
start_worker "$executor" /etc/proto-executor.yml
wait_worker Workers_execute "$executor:8982"

# remote BASE COMMAND ARGS...: Bazel in test/project against the server, with an output base of its own.
remote() {
  local base=$1 cmd=$2
  shift 2
  (cd "$project" && bazel --output_base="$work/$base" "$cmd" --config="$arch" \
    --remote_executor="grpc://localhost:$port" "$@")
}

# 1. The action runs on the executor (the main worker cannot execute) and the test passes.
remote base1 test //:greeting_test > "$work/t1.log" 2>&1 || fail "the first build failed"
grep -q 'PASSED' "$work/t1.log" || fail "the first build did not run the test"

# stop_worker NAME SIGNAL: signals the worker in NAME and waits for its process to end.
stop_worker() {
  local name=$1 signal=$2
  docker exec "$name" kill "-$signal" "$(docker exec "$name" cat /tmp/worker.pid)"
  for _ in {1..60}; do
    if ! docker exec "$name" pgrep -f buildfarm-shard-worker > /dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  fail "the $name worker did not stop"
}

# 2. Stop the executor. A new output base gets cache hits from the main CAS and the shared action
# cache: the outputs were written through, not left in the executor.
stop_worker "$executor" TERM
remote base2 test //:greeting_test > "$work/t2.log" 2>&1 || fail "the build without the executor failed"
grep -q 'remote cache hit' "$work/t2.log" || fail "the second build did not hit the remote cache"

# 3. Restart the executor with an empty cache. Forced execution fetches its inputs through the GRPC
# delegate from the main CAS; the executor's local cache fills from it.
docker exec "$executor" bash -c 'rm -rf /data/worker/cache'
docker exec "$executor" bash -c 'install -d -o buildfarm -g buildfarm -m 755 /data/worker/cache'
[[ -z $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] ||
  fail "the executor cache was not empty: $(docker exec "$executor" find /data/worker/cache -type f | head -3)"
start_worker "$executor" /etc/proto-executor.yml
wait_worker Workers_execute "$executor:8982"
remote base3 test --noremote_accept_cached //:greeting_test > "$work/t3.log" 2>&1 ||
  fail "forced execution on the fresh executor failed"
[[ -n $(docker exec "$executor" find /data/worker/cache -type f -print -quit) ]] ||
  fail "the fresh executor did not read inputs through its delegate"

# 4. Kill the executor while an action runs. The server requeues it; a new executor finishes it.
remote base4 build --noremote_accept_cached //executor_proto:slow > "$work/t4.log" 2>&1 &
build=$!
running=
for _ in {1..120}; do
  if docker exec "$executor" pgrep -f "sleep 8" > /dev/null 2>&1; then
    running=yes
    break
  fi
  sleep 0.5
done
[[ $running == yes ]] || fail "the slow action never ran on the executor"
stop_worker "$executor" KILL
start_worker "$executor" /etc/proto-executor.yml
wait_worker Workers_execute "$executor:8982"
if ! wait "$build"; then
  cat "$work/t4.log" >&2
  fail "the build with a killed executor failed"
fi
grep -q 'Build completed successfully' "$work/t4.log" || fail "the requeued action did not finish"

echo "ok: write-through, executor stop, empty executor read-through, killed executor requeue"
