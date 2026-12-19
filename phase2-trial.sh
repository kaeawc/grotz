#!/bin/bash
# The #29/#37 trial on Fly: one executor machine beside the main one, then a controlled overlap
# measurement. The main machine runs the image from main (deploy.yml), with the private link open
# to this executor only.
#
#   phase2-trial.sh create    make the executor app and machine, open the main machine's private link
#   phase2-trial.sh destroy   remove the executor app and close the private link
#
# Needs fly and gh, signed in, Docker for nothing (the image is built by Fly's builder), and the
# main app's name and key in ~/.config/grotz.
set -euo pipefail

main_app() { cat ~/.config/grotz/app; }
main_key() { cat ~/.config/grotz/key; }
state=$HOME/.claude/orchestrate/tinkworks__grotz/phase2
mkdir -p "$state"

die() { echo "phase2-trial: $*" >&2; exit 1; }

main_machine() {
  fly machine list --app "$(main_app)" --json | jq -r '.[0].id'
}

create() {
  local app image_id machine
  app=$(cat "$state/app" 2> /dev/null || true)
  if [[ -z $app ]]; then
    app=grotz-exec-$(openssl rand -hex 6)
    echo "$app" > "$state/app"
    fly apps create "$app" --org personal > /dev/null
  fi
  # The main machine's key: the executor answers its wake requests only with it (proxy/scale.go).
  printf 'GROTZ_KEY=%s\n' "$(main_key)" | fly secrets import --stage --app "$app" > /dev/null
  # A private flycast address, and no public one: the main machine wakes it there.
  if [[ $(fly ips list --app "$app" --json | jq 'map(select(.Type == "private_v6")) | length') -eq 0 ]]; then
    fly ips allocate-v6 --private --app "$app" > /dev/null
  fi
  # The executor's volume (fly-executor.toml.in). A machine made before it had none: replace it.
  if [[ $(fly volumes list --app "$app" --json | jq 'map(select(.name == "executor_data")) | length') -eq 0 ]]; then
    fly machine list --app "$app" --json | jq -r '.[].id' | while read -r old; do
      fly machine destroy "$old" --app "$app" --force > /dev/null
    done
    fly volumes create executor_data --app "$app" --region iad --size 40 --yes > /dev/null
  fi
  # A volume made smaller before: grow it (the machine's next start grows its file system).
  local volume size
  read -r volume size < <(fly volumes list --app "$app" --json | jq -r '.[] | select(.name == "executor_data") | "\(.id) \(.size_gb)"')
  if ((size < 40)); then fly volumes extend "$volume" --app "$app" --size 40 --yes > /dev/null; fi
  machine=$(main_machine)
  # The main machine sleeps when nobody builds; ssh needs it awake.
  fly machine start "$machine" --app "$(main_app)" > /dev/null 2>&1 || true
  fly machine wait "$machine" --app "$(main_app)" --state started --wait-timeout 2m > /dev/null \
    || die "the main machine did not start"
  # The image id of what the main machine runs: the executor must run exactly it.
  # ssh can refuse for a while after the machine reports started; retry, and don't let set -e
  # end the script without saying why.
  image_id=
  for _ in {1..12}; do
    image_id=$(fly ssh console --app "$(main_app)" -C 'sha256sum /etc/image-id' 2> /dev/null \
      | grep -oE '^[0-9a-f]{64}' | tail -1 || true)
    [[ -n $image_id ]] && break
    sleep 5
  done
  [[ -n $image_id ]] || die "could not read the main machine's image id"
  echo "$image_id" > "$state/image-id"
  sed -e "s|^app = \"REPLACED_BY_THE_DEPLOY_SCRIPT\"|app = \"$app\"|" fly-executor.toml.in > fly-executor.generated.toml
  # MAIN_HOST and EXECUTOR_NAME are private DNS names; the image id is this deploy's.
  python3 - fly-executor.generated.toml "$app" "$(main_app)" "$image_id" <<'PY'
import sys
path, app, main, image = sys.argv[1:]
s = open(path).read()
s = s.replace('MAIN_HOST = "REPLACED_BY_THE_DEPLOY_SCRIPT"', 'MAIN_HOST = "%s.internal"' % main)
s = s.replace('EXECUTOR_NAME = "REPLACED_BY_THE_DEPLOY_SCRIPT"', 'EXECUTOR_NAME = "%s.internal"' % app)
s = s.replace('MAIN_IMAGE_ID = "REPLACED_BY_THE_DEPLOY_SCRIPT"', 'MAIN_IMAGE_ID = "%s"' % image)
open(path, 'w').write(s)
PY
  # Run the main machine's own image: a separate build hashes to another image id (the dpkg
  # status and jars differ), and the executor would refuse to start.
  local image
  image=$(fly machine list --app "$(main_app)" --json | jq -r '.[0].config.image')
  [[ -n $image && $image != null ]] || die "could not read the main machine's image"
  fly deploy --app "$app" --config fly-executor.generated.toml --image "$image" --yes
  # The executor's private address, so that only it can reach the main machine's services.
  local address
  for _ in {1..60}; do
    address=$(fly machine list --app "$app" --json | jq -r '.[0].private_ip // empty' 2> /dev/null || true)
    [[ -n $address ]] && break
    sleep 5
  done
  [[ -n $address ]] || die "the executor has no private address"
  echo "$address" > "$state/executor-ip"
  fly machine update "$machine" --app "$(main_app)" --yes \
    --env "PRIVATE_PORTS=8980,8981,6379" --env "PRIVATE_ALLOW=$address" --env "EXECUTORS=$app.flycast" > /dev/null
  # A deploy leaves a stopped executor stopped, and one that started before the link opened may
  # have given up: start it now that the main machine lets it in.
  local executor
  executor=$(fly machine list --app "$app" --json | jq -r '.[0].id')
  fly machine start "$executor" --app "$app" > /dev/null 2>&1 || fly machine restart "$executor" --app "$app" > /dev/null
  echo "executor $app at $address; main machine $machine updated"
}

destroy() {
  local app
  app=$(cat "$state/app" 2> /dev/null || true)
  if [[ -n $app ]]; then
    fly apps destroy "$app" --yes
    rm -f "$state/app"
  fi
  fly machine update "$(main_machine)" --app "$(main_app)" --yes \
    --env "PRIVATE_PORTS=" --env "PRIVATE_ALLOW=" --env "EXECUTORS=" > /dev/null || true
  echo "executor removed; the private link is closed"
}

case ${1:-} in
  create) create ;;
  destroy) destroy ;;
  *) sed -n '2,9p' "$0" >&2; exit 2 ;;
esac
