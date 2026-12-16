#!/bin/bash
# What the image starts. The main role runs inside `proxy listen`'s network namespace, which
# nothing outside the machine can reach. The executor role must reach the main machine, so it runs
# outside it (#29, #37).
set -euo pipefail

case ${ROLE:-main} in
  main) exec /usr/local/bin/proxy listen /usr/local/bin/start ;;
  executor) exec /usr/local/bin/start-executor ;;
  *) echo "entrypoint: ROLE must be main or executor" >&2; exit 1 ;;
esac
