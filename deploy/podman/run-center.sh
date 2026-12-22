#!/usr/bin/env bash
# Runs N monitoring-center worker containers on this VM with Podman.
#   sudo ./run-center.sh [workers=2] [image=synmon-monitoring-center:0.3.0]
# Expects /etc/synmon/center.env and /etc/synmon/certs/{center.crt,center.key,ca.crt}.
# For boot persistence use the Quadlet unit in this folder instead.
set -euo pipefail
N=${1:-2}
IMAGE=${2:-synmon-monitoring-center:0.3.0}
ENV_FILE=/etc/synmon/center.env
CERTS=/etc/synmon/certs
[ -f "$ENV_FILE" ] || { echo "missing $ENV_FILE (see center.env.example)"; exit 1; }

for i in $(seq 1 "$N"); do
  name="synmon-worker-$i"
  podman rm -f "$name" >/dev/null 2>&1 || true
  extra=()
  # Only worker 1 reports the VM for cost tracking, so the VM is counted once.
  if [ "$i" -ne 1 ]; then extra+=(-e SYNMON_RESOURCE= -e SYNMON_RESOURCE_KIND=); fi
  podman run -d --name "$name" --restart=always \
    --env-file "$ENV_FILE" "${extra[@]}" \
    -e SYNMON_WORKER_ID="$(hostname -s)-$i" \
    -e SYNMON_HEALTH_PORT=$((9090 + i)) \
    -v "$CERTS:/certs:ro,Z" \
    --shm-size=512m --security-opt no-new-privileges --cap-drop=ALL \
    --network host \
    "$IMAGE"
  echo "started $name (health/metrics on :$((9090 + i)))"
done
