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

install -d -o buildfarm -g buildfarm -m 755 /data/worker
# Built here, from the template: the names differ per machine.
sed -e "s|@EXECUTOR_NAME@|$EXECUTOR_NAME|g" \
  -e "s|@MAIN_HOST@|$MAIN_HOST|g" \
  -e "s|@EXECUTE_WIDTH@|${EXECUTE_WIDTH:-16}|g" \
  -e "s|@INPUT_FETCH_WIDTH@|${INPUT_FETCH_WIDTH:-8}|g" \
  /etc/buildfarm-executor.yml.in > /etc/buildfarm-executor.yml

# In the machine's own network namespace, unlike the main role: the worker must reach the main
# machine. Each action still runs in the sandbox's own namespaces (no network), so this does not
# give an action the network.
java=(java -XX:+UseSerialGC -XX:TieredStopAtLevel=1 -XX:+ExitOnOutOfMemoryError -Xmx24g)
exec env -i PATH="$PATH" LANG=C.UTF-8 setpriv --reuid buildfarm --regid buildfarm --clear-groups \
  --bounding-set=-all "${java[@]}" \
  -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar /etc/buildfarm-executor.yml \
  --prometheus_port=9090
