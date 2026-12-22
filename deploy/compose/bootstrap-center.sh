#!/usr/bin/env bash
# Registers a monitoring center with the orchestrator and stores its shared
# key in .env, then starts the bundled worker profile.
#   ./bootstrap-center.sh <center-name> [region]
set -euo pipefail
cd "$(dirname "$0")"
NAME=${1:?usage: bootstrap-center.sh <center-name> [region]}
REGION=${2:-local}
source .env
API=${API:-http://localhost:8088}

[ -f certs/ca.crt ] || ../certs/gen-dev-certs.sh certs synmon-liaison-a,synmon-liaison-b "$NAME"
[ -f "certs/center-$NAME.crt" ] || ../certs/gen-dev-certs.sh certs synmon-liaison-a,synmon-liaison-b "$NAME"

RESP=$(curl -fsS -X POST "$API/v1/centers" -H "Authorization: Bearer $SYNMON_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' -d "{\"name\":\"$NAME\",\"region\":\"$REGION\",\"platform\":\"podman\"}")
KEY=$(echo "$RESP" | sed -n 's/.*"sharedKey":"\([^"]*\)".*/\1/p')
[ -n "$KEY" ] || { echo "could not create center: $RESP"; exit 1; }
sed -i.bak -e "s|^CENTER_NAME=.*|CENTER_NAME=$NAME|" -e "s|^CENTER_SHARED_KEY=.*|CENTER_SHARED_KEY=$KEY|" .env
echo "center $NAME registered; starting workers"
podman-compose --profile center up -d worker 2>/dev/null || docker compose --profile center up -d worker
