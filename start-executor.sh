#!/bin/bash
# The executor role: an execution-only Buildfarm worker on its own Fly machine, using the main
# machine's Buildfarm server, Valkey and CAS over the private link (proxy/private.go). ROLE=executor
# starts this from start.sh. It has no cache of its own that matters: its FILESYSTEM storage is a
# read-through in front of the main worker's GRPC CAS, and outputs are written through to the main
# worker (RemoteCasWriter) before a result is reported.
set -euo pipefail

# The same image must run on both machines: actions don't name the compiler, so a result from
# another image could be wrong (#29 workstream 5). MAIN_IMAGE_ID is sha256sum of the main machine's
# /etc/image-id.
[[ -n ${MAIN_IMAGE_ID:-} ]] || { echo "start-executor: MAIN_IMAGE_ID must be set" >&2; exit 1; }
if [[ $(sha256sum /etc/image-id | cut -d' ' -f1) != "$MAIN_IMAGE_ID" ]]; then
  echo "start-executor: this image differs from the main machine's; refusing to run" >&2
  exit 1
fi
[[ -n ${EXECUTOR_NAME:-} ]] || { echo "start-executor: EXECUTOR_NAME (this machine's private name) must be set" >&2; exit 1; }
[[ -n ${MAIN_HOST:-} ]] || { echo "start-executor: MAIN_HOST (the main machine's private name) must be set" >&2; exit 1; }
key=${GROTZ_KEY:-}
[[ ${#key} -ge 32 ]] || { echo "start-executor: GROTZ_KEY (the main machine's key) must be set" >&2; exit 1; }

# Answers the main machine's wake requests on port 8080 (fly-executor.toml.in), which is what starts
# this machine, so it goes first. It ends with 0 once the worker has been idle for
# EXECUTOR_IDLE_MINUTES, and then this stops the worker in order and the machine stops
# (proxy/scale.go). Only the key and the idle time go to it.
env -i PATH="$PATH" GROTZ_KEY="$key" EXECUTOR_IDLE_MINUTES="${EXECUTOR_IDLE_MINUTES:-5}" \
  setpriv --reuid 65534 --regid 65534 --clear-groups --bounding-set=-all --no-new-privs \
  /usr/local/bin/proxy awake &
awake=$!

# /data is a volume, so the cache outlives a stop. Keep it only after an orderly stop by this image,
# as start.sh does for the main machine: /data/clean is written then and names the image. Without it,
# start empty: a file cut short by a crash would pass for whole (Buildfarm doesn't check what it
# stored), and another image can have another compiler. The cache is only a read-through in front
# of the main worker's CAS, so emptying it loses nothing but time.
image=$(cat /etc/image-id)
if [[ -f /data/clean && $(cat /data/clean) == "$image" ]]; then
  echo "start-executor: kept the cache of the last orderly stop"
else
  echo "start-executor: no orderly stop by this image before this, so the cache starts empty"
  rm -rf /data/worker
fi
rm -f /data/clean
sync -f /data
rm -rf /data/worker/shard # what interrupted actions left
install -d -o buildfarm -g buildfarm -m 755 /data/worker
# The cache and the actions' working files must fit, or the worker takes actions and fails each
# one with "No space left on device" (Buildfarm doesn't give them back to the queue). /data holds
# nothing else, so its size is what counts, whatever the kept cache already uses.
cache_bytes=${CACHE_BYTES:-10737418240}
exec_bytes=${EXEC_SPACE_BYTES:-4294967296}
size=$(df --output=size -B1 /data | tail -1)
if ((size < cache_bytes + exec_bytes)); then
  echo "start-executor: /data holds $size bytes; the cache ($cache_bytes) and room for actions ($exec_bytes) need more" >&2
  exit 1
fi
# Built here, from the template: the names differ per machine.
sed -e "s|@EXECUTOR_NAME@|$EXECUTOR_NAME|g" \
  -e "s|@MAIN_HOST@|$MAIN_HOST|g" \
  -e "s|@EXECUTE_WIDTH@|${EXECUTE_WIDTH:-16}|g" \
  -e "s|@INPUT_FETCH_WIDTH@|${INPUT_FETCH_WIDTH:-8}|g" \
  -e "s|@CACHE_BYTES@|$cache_bytes|g" \
  /etc/buildfarm-executor.yml.in > /etc/buildfarm-executor.yml

# Buildfarm finds the CAS worker to write outputs to, and where blobs are, by the name the main
# worker registered in Valkey: 127.0.0.1:8981, which is right only inside the main machine's
# namespace. Here that address forwards to the main machine's private link, so the same name works.
# It outlives the exec below and ends with the machine.
env -i PATH="$PATH" setpriv --reuid 65534 --regid 65534 --clear-groups --bounding-set=-all \
  --no-new-privs /usr/local/bin/proxy forward 127.0.0.1:8981 "$MAIN_HOST:8981" &
for _ in {1..100}; do
  (: < /dev/tcp/127.0.0.1/8981) 2> /dev/null && break
  sleep 0.05
done
(: < /dev/tcp/127.0.0.1/8981) 2> /dev/null || { echo "start-executor: the forward to $MAIN_HOST:8981 did not start" >&2; exit 1; }

# In the machine's own network namespace, unlike the main role: the worker must reach the main
# machine. Each action still runs in the sandbox's own namespaces (no network), so this does not
# give an action the network.
java=(java -XX:+UseSerialGC -XX:TieredStopAtLevel=1 -XX:+ExitOnOutOfMemoryError -Xmx24g)
# No --bounding-set=-all or --no-new-privs, as in start.sh: the worker starts the sandbox, which is
# setuid root and needs its capabilities to set up each action.
env -i PATH="$PATH" LANG=C.UTF-8 setpriv --reuid buildfarm --regid buildfarm --clear-groups \
  "${java[@]}" \
  -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar /etc/buildfarm-executor.yml \
  --prometheus_port=9090 &
worker=$!

# On TERM (a stop or a deploy), end the worker and, if it ended in time, mark the cache whole. A
# worker told to stop while it starts waits for ever, and has nothing to keep yet: until its metrics
# port is open (it opens it once it has listed its cache), kill it. 100 s is less than kill_timeout.
stop() {
  trap '' TERM INT
  local signal=KILL limit=$((SECONDS + 100))
  if (: < /dev/tcp/127.0.0.1/9090) 2> /dev/null; then signal=TERM; fi
  kill -"$signal" "$worker" 2> /dev/null || true
  while kill -0 "$worker" 2> /dev/null && ((SECONDS < limit)); do sleep 0.2; done
  if kill -0 "$worker" 2> /dev/null; then
    kill -KILL "$worker" 2> /dev/null || true
    echo "start-executor: the worker did not stop in 100 s, so the next start is empty"
  elif [[ $signal == TERM ]]; then
    sync -f /data && echo "$image" > /data/clean && sync -f /data
    echo "start-executor: stopped, cache kept"
  fi
  exit 0
}
trap stop TERM INT
# The worker ending by itself is a failure: no marker. `proxy awake` ending with 0 is the idle stop.
status=0
wait -n -p ended "$worker" "$awake" || status=$?
if [[ $ended == "$awake" && $status == 0 ]]; then stop; fi
echo "start-executor: something ended that shouldn't have" >&2
kill -KILL "$worker" "$awake" 2> /dev/null || true
exit $((status == 0 ? 1 : status))
