#!/bin/bash
# One grotz per tenant: its own Fly app, volume and key. Turns the README's "Set up" into commands mek
# can run. Needs `fly`, signed in, and `openssl`. Run it from a copy of this repository: it deploys
# the fly.toml and Dockerfile next to it, which also say where the volume goes (region, size).
#
#   tenant.sh [--dry-run] create TENANT
#   tenant.sh [--dry-run] rotate-key TENANT
#   tenant.sh [--dry-run] destroy TENANT --yes
#   tenant.sh [--dry-run] executors TENANT COUNT
#   tenant.sh show TENANT
#
# `executors` gives the tenant COUNT executor machines (0 to $GROTZ_MAX_EXECUTORS, default 2), each
# its own app beside the tenant's (README, "A second machine"), that wake when actions queue and stop
# when idle. It creates or destroys apps to reach COUNT, then deploys every executor on the image the
# tenant's machine runs, and opens that machine's private link to them. Run it again after each deploy
# of the tenant's machine: an executor on another image refuses to start. It needs the tenant's
# machine awake for a moment, to read its image id over ssh, and `jq`.
#
# The app's name is half of the address, so it is a secret: it and the key go to stdout only (create,
# rotate-key, show), and what fly prints is kept out of the logs, shown only if a step fails, with the
# name and key blotted out. The tenant -> app mapping and the key are kept in
# $GROTZ_TENANT_DIR (default ~/.config/grotz/tenants), one file per tenant, mode 600.
# GROTZ_FLY_ORG, if set, is the organization to create apps in. Executor app names are kept there
# too, as executors=APP,APP.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
dir=${GROTZ_TENANT_DIR:-$HOME/.config/grotz/tenants}
dry=
secret_words=()
executors=()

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
  app="" key="" executors=()
  while IFS= read -r line; do
    case $line in
      app=*) app=${line#app=} ;;
      key=*) key=${line#key=} ;;
      executors=*) IFS=, read -r -a executors <<< "${line#executors=}" ;;
    esac
  done < "$file"
  [[ -n $app && -n $key ]] || die "the state file of $1 is incomplete"
  secret_words=("$app" "$key" ${executors[@]+"${executors[@]}"})
}
# save TENANT: writes the state file with mode 600, in a directory with mode 700.
save() {
  [[ -n $dry ]] && return 0
  (umask 077 && mkdir -p "$dir")
  chmod 700 "$dir"
  local list
  list=$(IFS=, && echo "${executors[*]+"${executors[*]}"}")
  (umask 077 && printf 'app=%s\nkey=%s\nexecutors=%s\n' "$app" "$key" "$list" > "$dir/$1.tmp")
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
  # Not staged: setting the secret restarts the machine with the new key. The executors check wake
  # requests with it.
  stage_key "$key" --app "$app"
  for executor in ${executors[@]+"${executors[@]}"}; do
    stage_key "$key" --app "$executor"
  done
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
  for executor in ${executors[@]+"${executors[@]}"}; do
    fly_do apps destroy "$executor" --yes
  done
  fly_do apps destroy "$app" --yes
  [[ -n $dry ]] || rm -f "$dir/$1"
}

# fly_out ARGS...: fly's stdout, for reading; on failure its output, blotted out, and the status.
fly_out() {
  local out status=0
  out=$(fly "$@" 2>&1 < /dev/null) || status=$?
  if ((status != 0)); then
    redact <<< "$out" >&2
    return "$status"
  fi
  printf '%s\n' "$out"
}

# set_executors TENANT COUNT: see the usage above.
set_executors() {
  local tenant=$1 count=$2 max=${GROTZ_MAX_EXECUTORS:-2} org=()
  if [[ ! $count =~ ^[0-9]+$ ]] || ((count > max)); then die "COUNT must be 0 to $max (GROTZ_MAX_EXECUTORS)"; fi
  load_or_dry "$tenant"
  [[ -z ${GROTZ_FLY_ORG:-} ]] || org=(--org "$GROTZ_FLY_ORG")
  # Fewer: the last ones go. The main machine's link is narrowed below.
  while ((${#executors[@]} > count)); do
    fly_do apps destroy "${executors[-1]}" --yes
    unset 'executors[-1]'
    save "$tenant"
  done
  # More: an app, its key, a private flycast address and no public one, and the volume for its cache.
  while ((${#executors[@]} < count)); do
    local new
    new=grotz-exec-$(openssl rand -hex 6)
    secret_words+=("$new")
    executors+=("$new")
    save "$tenant" # first, so that an app that was made is never lost
    fly_do apps create "$new" ${org[@]+"${org[@]}"}
    stage_key "$key" --stage --app "$new"
    fly_do ips allocate-v6 --private --app "$new"
    fly_do volumes create executor_data --app "$new" --region iad --size 40 --yes
  done
  local names=() addresses=()
  if ((count > 0)); then
    # The image the tenant's machine runs, and its id, which only the machine can tell.
    local machine image image_id
    if [[ -n $dry ]]; then
      machine=MACHINE image=IMAGE image_id=IMAGE_ID
      printf 'fly machine start MACHINE --app %q, then: fly ssh console --app %q -C %q\n' "$app" "$app" 'sha256sum /etc/image-id'
    else
      machine=$(fly_out machine list --app "$app" --json | jq -r '.[0].id')
      image=$(fly_out machine list --app "$app" --json | jq -r '.[0].config.image')
      [[ -n $machine && $machine != null && -n $image && $image != null ]] || die "could not read the tenant's machine"
      fly machine start "$machine" --app "$app" > /dev/null 2>&1 || true
      fly_do machine wait "$machine" --app "$app" --state started --wait-timeout 2m
      image_id=
      for _ in {1..12}; do
        image_id=$(fly ssh console --app "$app" -C 'sha256sum /etc/image-id' 2> /dev/null \
          | grep -oE '^[0-9a-f]{64}' | tail -1 || true)
        [[ -n $image_id ]] && break
        sleep 5
      done
      [[ -n $image_id ]] || die "could not read the image id of the tenant's machine"
    fi
    local executor config
    for executor in "${executors[@]}"; do
      config=$(mktemp)
      sed -e "s|^app = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|app = \"$executor\"|" \
        -e "s|MAIN_HOST = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|MAIN_HOST = \"$app.internal\"|" \
        -e "s|EXECUTOR_NAME = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|EXECUTOR_NAME = \"$executor.internal\"|" \
        -e "s|MAIN_IMAGE_ID = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|MAIN_IMAGE_ID = \"$image_id\"|" \
        "$root/fly-executor.toml.in" > "$config"
      ! grep -q REPLACED_BY_THE_DEPLOY_SCRIPT "$config" || die "fly-executor.toml.in has a field this doesn't fill"
      fly_do deploy --app "$executor" --config "$config" --image "$image" --ha=false --yes
      rm -f "$config"
      names+=("$executor.flycast")
      if [[ -n $dry ]]; then
        addresses+=("ADDRESS")
      else
        local address=
        for _ in {1..60}; do
          address=$(fly_out machine list --app "$executor" --json | jq -r '.[0].private_ip // empty' || true)
          [[ -n $address ]] && break
          sleep 5
        done
        [[ -n $address ]] || die "an executor has no private address"
        addresses+=("$address")
      fi
    done
  fi
  # The tenant's machine: its private link open to these executors only, and their names to wake.
  # Secrets, not [env]: they must outlive its next deploy from fly.toml. An empty list closes the link.
  local ports=
  ((count == 0)) || ports=8980,8981,6379
  local link
  link=$(printf 'PRIVATE_PORTS=%s\nPRIVATE_ALLOW=%s\nEXECUTORS=%s\n' "$ports" \
    "$(IFS=, && echo "${addresses[*]+"${addresses[*]}"}")" "$(IFS=, && echo "${names[*]+"${names[*]}"}")")
  if [[ -n $dry ]]; then
    printf 'fly secrets import --app %q <<< %q\n' "$app" "$link"
  else
    local out status=0
    out=$(fly secrets import --app "$app" <<< "$link" 2>&1) || status=$?
    if ((status != 0)); then
      redact <<< "$out" >&2
      return "$status"
    fi
    echo "tenant.sh: $tenant has $count executor(s)"
  fi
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
  executors) set_executors "$tenant" "${3:-}" ;;
  show) show "$tenant" ;;
  *) usage ;;
esac
