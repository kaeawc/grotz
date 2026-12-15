#!/bin/bash
# One grotz per tenant: its own Fly app, volume and key. Turns the README's "Set up" into commands mek
# can run. Needs `fly`, signed in, and `openssl`. Run it from a copy of this repository: it deploys
# the fly.toml and Dockerfile next to it, which also say where the volume goes (region, size).
#
#   tenant.sh [--dry-run] create TENANT
#   tenant.sh [--dry-run] rotate-key TENANT
#   tenant.sh [--dry-run] destroy TENANT --yes
#   tenant.sh show TENANT
#
# The app's name is half of the address, so it is a secret: it and the key go to stdout only (create,
# rotate-key, show), and what fly prints is kept out of the logs, shown only if a step fails, with the
# name and key blotted out. The tenant -> app mapping and the key are kept in
# $GROTZ_TENANT_DIR (default ~/.config/grotz/tenants), one file per tenant, mode 600.
# GROTZ_FLY_ORG, if set, is the organization to create apps in.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
dir=${GROTZ_TENANT_DIR:-$HOME/.config/grotz/tenants}
dry=
secret_words=()

die() {
  echo "tenant.sh: $*" >&2
  exit 1
}
usage() {
  sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed -n '/^#   /s/^# *//p' >&2
  exit 2
}

# Blots out the app name and the key in whatever is on stdin.
redact() {
  local text
  text=$(cat)
  for word in ${secret_words[@]+"${secret_words[@]}"}; do
    text=${text//"$word"/'<redacted>'}
  done
  printf '%s\n' "$text"
}

# fly ARGS...: in a dry run, prints the command. Otherwise runs it with its output held back, and
# shows it (blotted out) only on failure.
fly_do() {
  if [[ -n $dry ]]; then
    printf 'fly'
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  local out status=0
  out=$(fly "$@" 2>&1 < /dev/null) || status=$?
  if ((status != 0)); then
    redact <<< "$out" >&2
    return "$status"
  fi
}

# stage_key KEY ARGS...: `fly secrets import ARGS...` with GROTZ_KEY on stdin.
stage_key() {
  local key=$1
  shift
  if [[ -n $dry ]]; then
    printf "printf 'GROTZ_KEY=%%s\\\\n' '<redacted>' | fly secrets import"
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  local out status=0
  out=$(printf 'GROTZ_KEY=%s\n' "$key" | fly secrets import "$@" 2>&1) || status=$?
  if ((status != 0)); then
    redact <<< "$out" >&2
    return "$status"
  fi
}

valid_tenant() { [[ $1 =~ ^[a-z0-9][a-z0-9_-]{0,63}$ ]]; }

# load TENANT: sets app and key from the state file.
load() {
  local file=$dir/$1 line
  [[ -f $file ]] || die "no tenant named $1"
  app="" key=""
  while IFS= read -r line; do
    case $line in
      app=*) app=${line#app=} ;;
      key=*) key=${line#key=} ;;
    esac
  done < "$file"
  [[ -n $app && -n $key ]] || die "the state file of $1 is incomplete"
  secret_words=("$app" "$key")
}
# save TENANT: writes the state file with mode 600, in a directory with mode 700.
save() {
  [[ -n $dry ]] && return 0
  (umask 077 && mkdir -p "$dir")
  chmod 700 "$dir"
  (umask 077 && printf 'app=%s\nkey=%s\n' "$app" "$key" > "$dir/$1.tmp")
  mv "$dir/$1.tmp" "$dir/$1"
}
# The lines for the project's user.bazelrc (README, "Set up").
bazelrc() {
  printf 'build:fly --remote_executor=grpcs://%s.fly.dev\nbuild:fly --remote_header=x-grotz-key=%s\n' "$app" "$key"
}
report() {
  printf 'app: %s\nurl: grpcs://%s.fly.dev\n' "$app" "$app"
  bazelrc
}

create() {
  local tenant=$1 org=()
  [[ ! -e $dir/$tenant ]] || die "tenant $tenant exists; destroy it first or choose another name"
  app=grotz-$(openssl rand -hex 6)
  key=$(openssl rand -hex 32)
  secret_words=("$app" "$key")
  [[ -z ${GROTZ_FLY_ORG:-} ]] || org=(--org "$GROTZ_FLY_ORG")
  # Written first, so an app that was made is never lost if a later step fails.
  save "$tenant"
  if ! { fly_do apps create "$app" ${org[@]+"${org[@]}"} \
    && fly_do ips allocate-v4 --shared --app "$app" \
    && stage_key "$key" --stage --app "$app" \
    && fly_do deploy --local-only --ha=false --app "$app" --config "$root/fly.toml" --yes "$root"; }; then
    echo "tenant.sh: creating $tenant failed part way; run '$0 destroy $tenant --yes' to clean up, then try again" >&2
    return 1
  fi
  [[ -n $dry ]] || report
  [[ -z $dry ]] || echo "# dry run: nothing was created or saved; the name and key above are made up for this run" >&2
}

rotate_key() {
  load_or_dry "$1"
  key=$(openssl rand -hex 32)
  [[ -n $dry ]] || secret_words=("$app" "$key")
  # Not staged: setting the secret restarts the machine with the new key.
  stage_key "$key" --app "$app"
  if [[ -z $dry ]]; then
    save "$1"
    report
  fi
}

destroy() {
  local yes=$2
  [[ $yes == --yes ]] || die "destroy removes the app $1 and its volume for good; add --yes"
  load_or_dry "$1"
  # Destroying an app removes its machines, volumes and IPs.
  fly_do apps destroy "$app" --yes
  [[ -n $dry ]] || rm -f "$dir/$1"
}

show() {
  load "$1"
  report
}

# In a dry run the tenant needn't exist: use a stand-in name.
load_or_dry() {
  if [[ -n $dry && ! -f $dir/$1 ]]; then
    app=grotz-0123456789ab key=
    echo "# dry run: no state for $1, so the app name below is a stand-in" >&2
  else
    load "$1"
  fi
}

[[ ${1:-} == --dry-run ]] && { dry=yes; shift; }
cmd=${1:-}
tenant=${2:-}
[[ -n $cmd && -n $tenant ]] || usage
valid_tenant "$tenant" || die "tenant names are lowercase letters, digits, - and _ (at most 64)"
case $cmd in
  create) create "$tenant" ;;
  rotate-key) rotate_key "$tenant" ;;
  destroy) destroy "$tenant" "${3:-}" ;;
  show) show "$tenant" ;;
  *) usage ;;
esac
