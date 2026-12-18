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

# /data is a volume, so the cache would outlive this start. Start it empty: a file cut short by a
# crash would pass for whole, and a cache from another image could hold results for another compiler.
# It is only a read-through in front of the main worker's CAS, so nothing is lost.
rm -rf /data/worker
install -d -o buildfarm -g buildfarm -m 755 /data/worker
# The cache and the actions' working files must fit, or the worker takes actions and fails each
# one with "No space left on device" (Buildfarm doesn't give them back to the queue).
cache_bytes=${CACHE_BYTES:-10737418240}
exec_bytes=${EXEC_SPACE_BYTES:-4294967296}
available=$(df --output=avail -B1 /data | tail -1)
if ((available < cache_bytes + exec_bytes)); then
  echo "start-executor: /data has $available bytes free; the cache ($cache_bytes) and room for actions ($exec_bytes) need more" >&2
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
exec env -i PATH="$PATH" LANG=C.UTF-8 setpriv --reuid buildfarm --regid buildfarm --clear-groups \
  "${java[@]}" \
  -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar /etc/buildfarm-executor.yml \
  --prometheus_port=9090
