#!/usr/bin/env bash
# Onboard a monitoring center onto a registered cloud cluster in one step:
# registers the center, issues its key and client certificate, deploys it and
# waits until the workers are ready.
#
#   SYNMON_API=https://synmon.example.com SYNMON_TOKEN=... ./onboard-center.sh <center> <target> [region]
#   ... ./onboard-center.sh --dry-run <center> <target>   # validate against the cluster only
#   ... ./onboard-center.sh --package <center> <target>   # write deploy-<center>.sh for an unreachable cluster
#   ... ./onboard-center.sh --rotate <center> <target>    # new key + certificate, redeploy
#
# Extra package options as JSON: OPTIONS='{"replicas":3,"autoscale":{"min":2,"max":8},"spotNodes":true}'
set -euo pipefail
: "${SYNMON_API:?set SYNMON_API}" "${SYNMON_TOKEN:?set SYNMON_TOKEN (admin token or an OIDC access token)}"
MODE=apply; DRY=false; ROTATE=false
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=true ;;
    --package) MODE=package ;;
    --rotate) ROTATE=true ;;
    -*) echo "unknown option $1" >&2; exit 2 ;;
    *) break ;;
  esac; shift
done
CENTER=${1:?center}; TARGET=${2:?target}; REGION=${3:-}
body=$(jq -n --arg c "$CENTER" --arg t "$TARGET" --arg r "$REGION" --arg m "$MODE" \
  --argjson dry "$DRY" --argjson rot "$ROTATE" --argjson o "${OPTIONS:-{\}}" \
  '{center:$c, target:$t, region:$r, mode:$m, dryRun:$dry, rotate:$rot, format:"script", options:$o}')
api() { curl -fsS --proto '=https' -H "Authorization: Bearer $SYNMON_TOKEN" -H 'Content-Type: application/json' "$@"; }
if [ "$MODE" = package ]; then
  umask 077
  api -X POST "$SYNMON_API/v1/onboard" -d "$body" -o "deploy-$CENTER.sh"
  chmod 700 "deploy-$CENTER.sh"
  echo "wrote deploy-$CENTER.sh (contains credentials; send it encrypted, run it with --get-credentials, then delete it)"
  exit 0
fi
resp=$(api -X POST "$SYNMON_API/v1/onboard" -d "$body") || { echo "onboarding failed" >&2; exit 1; }
echo "$resp" | jq '{center: .center.name, keyFingerprint, status: .deployment.status, namespace: .deployment.namespace, certNotAfter: .deployment.certNotAfter, notes: .deployment.notes, error: .deployment.error}'
[ "$DRY" = true ] && exit 0
id=$(echo "$resp" | jq -r .deployment.id)
for _ in $(seq 1 60); do
  st=$(api "$SYNMON_API/v1/deploy/deployments/$id")
  if [ "$(echo "$st" | jq -r '.rollout.complete // false')" = true ]; then
    echo "$st" | jq -c '{rollout}'; echo "center $CENTER is running on $TARGET"; exit 0
  fi
  echo "$st" | jq -c '{rollout}'; sleep 10
done
echo "rollout not complete after 10 minutes; check the workers' events in the cluster" >&2; exit 1
