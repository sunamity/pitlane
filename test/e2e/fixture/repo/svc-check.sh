#!/bin/bash
# Fixture check for services: the redis sidecar must resolve and answer by its service name. Its
# readiness check (ready: tcp) holds the job back until redis listens, so one attempt must do.
set -u
getent hosts redis || { echo "[svc] redis does not resolve"; exit 1; }
reply=$(timeout 5 bash -c 'exec 3<>/dev/tcp/redis/6379; printf "PING\r\n" >&3; head -n 1 <&3' 2>/dev/null) || reply=
case "$reply" in
  +PONG*) echo "[svc] redis answered PONG"; exit 0 ;;
esac
echo "[svc] redis did not answer on the first try: $reply"
exit 1
