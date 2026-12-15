#!/bin/bash
# Times three builds of a repository that builds on grotz and prints one row for the README's
# "Measured" table: cold (nothing in Bazel's own output base, the remote cache still used), nothing
# changed, and one line changed in a leaf source file. Needs bazelisk (as `bazel`). Run it after a
# build of the same commit has filled the cache, or "cold" is a build of everything. The checkout is
# left as it was. It needs the key in the repository's own Bazel configuration, as for any build.
#
#   test/measure.sh [--config NAME] [--dry-run] CHECKOUT [LEAF_SOURCE_FILE]
#
# --config NAME  the Bazel config that points at grotz (default fly)
# --dry-run      print the commands and the row's header, run nothing
# Without a leaf file the one-line build is left out.
set -euo pipefail

config=fly
dry=false
args=()
while [[ $# -gt 0 ]]; do
  case $1 in
    --config) config=${2:?--config needs a name}; shift 2 ;;
    --dry-run) dry=true; shift ;;
    *) args+=("$1"); shift ;;
  esac
done
[[ ${#args[@]} -ge 1 && ${#args[@]} -le 2 ]] || {
  sed -n '9p' "$0" >&2
  exit 2
}
checkout=$(cd "${args[0]}" && pwd)
leaf=${args[1]:-}
# A worktree's directory is not the repository: take the name from origin when there is one.
repo=$(git -C "$checkout" remote get-url origin 2> /dev/null | sed -E 's#.*/##; s#\.git$##' || true)
[[ -n $repo ]] || repo=$(basename "$checkout")
log=$(mktemp)
original=$(mktemp)
touched=false
restore() {
  if $touched; then cp "$original" "$checkout/$leaf"; fi
  rm -f "$log" "$original"
}
trap restore EXIT

fail() {
  echo "FAILED: $*" >&2
  exit 1
}

now() { perl -MTime::HiRes=time -e 'printf "%.3f\n", time'; }

# run COMMAND ARGS...: runs bazel in the checkout and keeps its output in $log.
run() {
  if $dry; then
    echo "+ (cd $checkout && bazel $*)" >&2
    : > "$log"
  else
    (cd "$checkout" && bazel "$@") > "$log" 2>&1 || {
      tail -30 "$log" >&2
      fail "bazel $* failed"
    }
  fi
}

# measure NAME: times the test build, leaves the seconds in $secs and the figures of its summary
# in $path, $remote and $hits. The summary reads "9 processes: 4 remote cache hit, 5 internal."
# A plain "4 remote" ran there.
secs=- path=- remote=- hits=-
measure() {
  local start end
  start=$(now)
  run test "--config=$config" //...
  end=$(now)
  secs=$(awk -v a="$start" -v b="$end" 'BEGIN { printf "%.0f s", b - a }')
  if $dry; then
    secs=- path=- remote=- hits=-
    return
  fi
  # Bazel 9 puts it on the elapsed-time line: "Elapsed time: 12.3s, Critical Path: 4.5s".
  path=$(sed -nE 's/^INFO: .*Critical Path: ([^ ,]+).*/\1/p' "$log" | tail -1)
  local summary
  summary=$(grep -E '^INFO: [0-9]+ processes?:' "$log" | tail -1 || true)
  hits=$(sed -nE 's/.* ([0-9]+) remote cache hits?.*/\1/p' <<< "$summary")
  remote=$(sed -nE 's/.* ([0-9]+) remote[,.].*/\1/p' <<< "$summary")
  : "${path:=-}" "${hits:=0}" "${remote:=0}"
}

# Cold: a fresh output base, so that nothing is there on this machine; --expunge removes it.
if $dry; then echo "+ (cd $checkout && bazel clean --expunge)" >&2; else
  (cd "$checkout" && bazel clean --expunge) > "$log" 2>&1 || fail "bazel clean --expunge failed"
fi
measure cold
cold=$secs cold_path=$path cold_remote=$remote cold_hits=$hits

measure no-op
noop=$secs noop_path=$path noop_remote=$remote noop_hits=$hits

one=- one_path=- one_remote=- one_hits=-
if [[ -n $leaf ]]; then
  [[ -f $checkout/$leaf ]] || $dry || fail "$leaf is not a file in $checkout"
  case $leaf in
    *.py | *.sh | *.bzl | *.bazel | *.toml | *.yaml | *.yml | *.rb) comment='# grotz measure' ;;
    *) comment='// grotz measure' ;;
  esac
  if $dry; then
    echo "+ append '$comment' to $checkout/$leaf, restored afterwards" >&2
  else
    cp "$checkout/$leaf" "$original"
    touched=true
    printf '\n%s %s\n' "$comment" "$(now)" >> "$checkout/$leaf"
  fi
  measure one-line
  one=$secs one_path=$path one_remote=$remote one_hits=$hits
  if ! $dry; then
    cp "$original" "$checkout/$leaf"
    touched=false
  fi
fi

# One row; the three builds' figures go in the last two columns as cold / no-op / one-line.
echo '| repo | date | cold | no-op | one-line | critical path | remote actions / cache hits |' >&2
echo "| $repo | $(date +%F) | $cold | $noop | $one | $cold_path / $noop_path / $one_path |" \
  "$cold_remote / $cold_hits, $noop_remote / $noop_hits, $one_remote / $one_hits |"
