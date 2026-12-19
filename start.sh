#!/bin/bash
# Runs Valkey, Buildfarm and the proxy, each as its own user, and stops them in an order that keeps
# the cache. `proxy listen` starts this in a network namespace that nothing outside can reach.
# The executor role (#29, #37) is dispatched by entrypoint.sh, before that namespace.
set -euo pipefail

if [[ ${ROLE:-main} != main ]]; then echo "start: ROLE must be main here; the executor is entrypoint.sh's" >&2; exit 1; fi

# HISTORY_FD and HISTORY_PID are there when DATABASE_URL is: the pipe to `proxy history`, which
# `proxy listen` started outside the namespace (proxy/history.go). Only `proxy serve` writes to it.
history_fd=${HISTORY_FD:-}
history_pid=${HISTORY_PID:-}
# WAKE_FD is there when EXECUTORS is: the pipe to `proxy wake` (proxy/scale.go). Only `proxy serve`
# writes to it.
wake_fd=${WAKE_FD:-}

# run USER COMMAND...: with an empty environment (this one holds the key), without the open port and
# without the pipes to the history and to the executors.
run() {
  local user=$1
  shift
  exec {LISTENER_FD}>&-
  if [[ -n $history_fd ]]; then exec {history_fd}>&-; fi
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  exec env -i PATH="$PATH" LANG=C.UTF-8 setpriv --reuid "$user" --regid "$user" --clear-groups "$@"
}
redis() { timeout 60 valkey-cli -h 127.0.0.1 "$@"; }

# /data/clean is there only after an orderly stop, and names the image that wrote the cache.
# Without it, start empty:
# - After a crash of the machine, a file may be cut short. Buildfarm doesn't flush what it stores or
#   check it when it starts, so it would give the file to an action as if it were whole.
# - Another image can have another compiler in /usr/bin. Actions don't name it as an input, so old
#   results would pass for new ones.
# - If a start failed, the cache may be why, and the next start would fail too.
# So the marker goes before anything uses the cache, and only an orderly stop puts it back.
trap 'exit 0' TERM INT
image=$(cat /etc/image-id)
mark_clean() { echo "$image" > /data/clean && sync -f /data; }
whole=
if [[ -f /data/clean && $(cat /data/clean) == "$image" ]]; then
  whole=yes
  trap 'mark_clean || true; exit 0' TERM INT # until Buildfarm runs, nothing changes the cache
fi
rm -f /data/clean
sync -f /data
if [[ -z $whole ]]; then
  echo "start: no orderly stop by this image before this, so the cache starts empty"
  rm -rf /data/redis /data/worker
fi
# What interrupted actions left.
rm -rf /data/worker/shard
install -d -o redis -g redis -m 700 /data/redis
install -d -o buildfarm -g buildfarm -m 755 /data/worker

# Valkey saves once, on an orderly stop (below). Losing an entry is a miss.
run redis --bounding-set=-all --no-new-privs valkey-server --bind 127.0.0.1 --dir /data/redis \
  --save '' --appendonly no --maxmemory 512mb --maxmemory-policy volatile-lru &
redis_pid=$!
# Seconds. Whatever hangs, the machine must not stay awake for it.
start_limit=300
stop_limit=100 # less than kill_timeout in fly.toml
until [[ $(redis ping 2>&1) == PONG ]]; do
  if [[ ! -d /proc/$redis_pid || $SECONDS -ge $start_limit ]]; then
    echo "start: Valkey doesn't answer, so the next start is empty"
    exit 1
  fi
  sleep 0.05
done

# How to end Buildfarm. A worker that is told to stop while it starts waits for ever. Until it has taken
# a call there is nothing to finish, so kill it.
end_buildfarm=KILL
# Ends everything and saves what keeps the cache. Any step that fails leaves out the marker.
save() {
  pkill -U keycheck || true
  # The server, the worker and, because it would wait for them, its running actions: the sandbox
  # keeps the worker as its real user.
  while pkill -"$end_buildfarm" -U buildfarm; do sleep 0.5; done
  # Keep only results. What was queued or running belongs to builds that are gone, and the worker
  # lists its files again when it starts.
  redis --scan | { grep -v '^ActionCache:' || true; } | xargs -r -d '\n' valkey-cli -h 127.0.0.1 unlink | tail -1
  # Valkey gives the dump its name when it is whole, so without the old one, its being there says that
  # this save worked.
  rm -f /data/redis/dump.rdb
  redis shutdown save
  [[ -f /data/redis/dump.rdb ]] && sync -f /data && mark_clean
}
# alive PID: it runs (a zombie has ended).
alive() {
  local state
  [[ -r /proc/$1/stat ]] && read -r _ _ state _ < "/proc/$1/stat" 2> /dev/null && [[ $state != Z ]]
}
# The proxy has ended, so once this copy of the pipe is closed, the history reads the end, sends the
# last batch and ends. It gets 15 s (stop_limit + 15 < kill_timeout), and never changes how this ends.
end_history() {
  # `proxy wake` ends when its pipe does; it holds nothing to save.
  if [[ -n $wake_fd ]]; then exec {wake_fd}>&-; fi
  [[ -n $history_fd ]] || return 0
  exec {history_fd}>&-
  local limit=$((SECONDS + 15))
  while alive "$history_pid" && [[ $SECONDS -lt $limit ]]; do sleep 0.1; done
  if alive "$history_pid"; then
    echo "start: the history didn't end in 15 s; its last calls are lost"
    kill -KILL "$history_pid" 2> /dev/null || true
  fi
}
# stop STATUS: ends with STATUS even if saving fails, because a failure would start the machine again.
stop() {
  trap '' TERM INT
  echo "start: stopping"
  save &
  local saver=$! limit=$((SECONDS + stop_limit))
  while [[ -d /proc/$saver && $SECONDS -lt $limit ]]; do sleep 0.1; done
  if [[ -d /proc/$saver ]]; then
    # The saver first, so that it can't go on and call the cache clean.
    kill -KILL "$saver" || true
    echo "start: still running after $stop_limit s:"
    ps -o user,etimes,stat,args -U redis,buildfarm,keycheck | cut -c1-150 || true
    pkill -KILL -U redis,buildfarm,keycheck || true
  elif wait "$saver"; then
    echo "start: stopped, cache kept"
    end_history || true
    exit "$1"
  fi
  echo "start: stopped, but the cache could not be saved, so the next start is empty"
  end_history || true
  exit "$1"
}
trap 'stop 0' TERM INT

java=(java -XX:+UseSerialGC -XX:TieredStopAtLevel=1 -XX:+ExitOnOutOfMemoryError)
run buildfarm --bounding-set=-all --no-new-privs "${java[@]}" -Xmx2g \
  -jar /opt/buildfarm-server.jar /etc/buildfarm.yml &
server_pid=$!
# No --no-new-privs: the worker starts the sandbox, which is setuid root.
run buildfarm "${java[@]}" -Xmx6g \
  -jar /app/build_buildfarm/buildfarm-shard-worker_deploy.jar /etc/buildfarm.yml \
  --prometheus_port=9090 &
worker_pid=$!

# Take calls only when the worker has listed its files. Until then they wait on the open port. The
# worker opens its metrics port when it is done. It registered as read-only before that and would
# correct it 10 s later, at every wake-up, so correct it here: read_only is field 5 of the
# registration (a protocol buffer), and the last value of a field counts.
ready() {
  local registration
  (: < /dev/tcp/127.0.0.1/8980 && : < /dev/tcp/127.0.0.1/9090) 2> /dev/null || return
  registration=$(redis hget Workers_storage 127.0.0.1:8981)
  [[ -n $registration ]] || return
  redis hset Workers_storage 127.0.0.1:8981 \
    "$({ base64 -d <<< "$registration" && printf '\050\000'; } | base64 -w0)" > /dev/null
}
until ready; do
  for pid in "$redis_pid" "$server_pid" "$worker_pid"; do
    if [[ ! -d /proc/$pid || $SECONDS -ge $start_limit ]]; then
      echo "start: not ready after $SECONDS s, so the next start is empty"
      exit 1 # not `stop`, which would keep the cache
    fi
  done
  sleep 0.1
done
end_buildfarm=TERM
setpriv --reuid keycheck --regid keycheck --clear-groups --bounding-set=-all --no-new-privs proxy serve &
proxy_pid=$!
echo "start: ready after $SECONDS s"

# The proxy ends with 0 when nobody has called for a while; then the machine stops until the next
# call. Anything else that ends is a failure, and Fly starts the machine again.
if wait -n -p ended && [[ $ended == "$proxy_pid" ]]; then
  stop 0
fi
echo "start: something ended that shouldn't have"
stop 1
