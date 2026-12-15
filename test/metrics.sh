#!/bin/bash
# Checks the Prometheus endpoints through the proxy, which need the key. Needs GROTZ_KEY.
#
#   GROTZ_KEY=... test/metrics.sh grpc://localhost:8080
set -euo pipefail

endpoint=$1
base="https://${endpoint#grpcs://}"
if [[ $endpoint == grpc://* ]]; then base="http://${endpoint#grpc://}"; fi
fail() {
  echo "FAILED: $*" >&2
  exit 1
}

server=$(curl -fsS --max-time 60 -H "x-grotz-key: $GROTZ_KEY" "$base/metrics")
grep -q '^queued_time_s_count' <<< "$server" || fail "server metrics has no queued_time_s"
grep -q '^dispatched_operations_size' <<< "$server" || fail "server metrics has no dispatched_operations_size"
worker=$(curl -fsS --max-time 60 -H "x-grotz-key: $GROTZ_KEY" "$base/metrics/worker")
grep -q '^execution_time_ms_count' <<< "$worker" || fail "worker metrics has no execution_time_ms"
code=$(curl -sS --max-time 60 -o /dev/null -w '%{http_code}' "$base/metrics")
if [[ $code == 200 ]]; then fail "server metrics without a key answered 200"; fi
echo "metrics ok"
