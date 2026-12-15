#!/bin/bash
# Checks a running server from outside, local or on Fly. Needs bazelisk (as `bazel`) and curl.
#
#   GROTZ_KEY=... test/smoke.sh grpc://localhost:8080 [amd64|arm64]          everything
#   GROTZ_KEY=... test/smoke.sh grpc://localhost:8080 [amd64|arm64] cached   after that and a restart
set -euo pipefail

endpoint=$1
arch=${2:-amd64}
mode=${3:-all}
cd "$(dirname "$0")/project"
log=$(mktemp)
trap 'rm -f "$log"' EXIT

fail() {
  echo "FAILED: $*" >&2
  exit 1
}

# grpc_status METHOD [KEY]: the status of a call with an empty request.
grpc_status() {
  local http2=(--http2 "https://${endpoint#grpcs://}/$1") header=()
  if [[ $endpoint == grpc://* ]]; then
    http2=(--http2-prior-knowledge "http://${endpoint#grpc://}/$1")
  fi
  if [[ $# -gt 1 ]]; then header=(-H "x-grotz-key: $2"); fi
  printf '\0\0\0\0\0' | curl -sS --max-time 120 -o /dev/null -D - -X POST --data-binary @- \
    -H 'content-type: application/grpc' -H 'te: trailers' ${header[@]+"${header[@]}"} "${http2[@]}" |
    tr -d '\r' | sed -n 's/^grpc-status: //p'
}

# remote COMMAND ARGS...: bazel against the server. The key goes through a file, not the command
# line, where other users could see it.
rc=$(mktemp)
trap 'rm -f "$log" "$rc"' EXIT
printf 'common --remote_header=x-grotz-key=%s\n' "$GROTZ_KEY" > "$rc"
remote() {
  bazel --bazelrc="$rc" "$1" --config="$arch" --remote_executor="$endpoint" "${@:2}" 2>&1 | tee "$log"
}

# The summary reads "9 processes: 4 remote cache hit, 5 internal." A plain "4 remote" ran there.
all_cached() {
  remote clean > /dev/null
  remote test //...
  grep -Eq 'processes?: .*[0-9]+ remote cache hit' "$log" || fail "no cache hits"
  if grep -Eq 'processes?: (.* )?[0-9]+ remote[,.]' "$log"; then fail "something ran again"; fi
}

# refused TARGET MESSAGE: it must fail, and say why.
refused() {
  if remote build "//:$1"; then fail "$1 was built"; fi
  grep -Eq "$2" "$log" || fail "$1 failed for another reason"
}
out='a link out of the action.s directory'

if [[ $mode == cached ]]; then
  all_cached
  # Only here: Valkey's data is a file only after a first stop.
  refused steals_redis_data "$out"
  echo "PASSED: everything came from the cache"
  exit
fi

capabilities=build.bazel.remote.execution.v2.Capabilities/GetCapabilities
for method in $capabilities grpc.health.v1.Health/Check \
  grpc.reflection.v1.ServerReflection/ServerReflectionInfo no.such.Service/Method; do
  [[ $(grpc_status "$method") == 16 ]] || fail "$method without a key"
  [[ $(grpc_status "$method" "$(printf '%064d' 0)") == 16 ]] || fail "$method with a wrong key"
done
[[ $(grpc_status $capabilities "$GROTZ_KEY") == 0 ]] || fail "the right key is refused"
echo "ok: refused without the right key"

remote clean > /dev/null
remote test //... --noremote_accept_cached
grep -Eq 'processes?: (.* )?[0-9]+ remote[,.]' "$log" || fail "nothing ran remotely"
all_cached

refused steals_key "$out"
refused tmpdir_out 'TEST_TMPDIR: .*path escapes'
refused link_out "$out"
refused links_in_a_circle 'a link to a directory that holds it'
refused fifo 'not a file, a directory or a link'
echo "PASSED"
