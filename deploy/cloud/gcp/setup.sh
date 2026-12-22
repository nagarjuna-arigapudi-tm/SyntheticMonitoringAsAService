#!/usr/bin/env bash
# One-time Google Cloud set-up for the synmon orchestrator on GKE (Workload
# Identity, Cloud KMS, Artifact Registry, Secret Manager, Cloud SQL IAM auth
# or Firestore) and for clusters that receive centers.
#
#   PROJECT=synmon-prod REGION=europe-west4 STORE=postgres SQL_INSTANCE=synmon ./setup.sh orchestrator
#   PROJECT=synmon-prod TARGET_PROJECT=centers-prod ./setup.sh target
#
# Needs: gcloud, kubectl, jq and the synmon binary.
set -euo pipefail
: "${PROJECT:?set PROJECT}"
REGION=${REGION:-europe-west4}
NS=${NS:-synmon}
STORE=${STORE:-postgres}   # postgres (Cloud SQL / AlloyDB, IAM auth) | firestore
ORCH=synmon-orchestrator@$PROJECT.iam.gserviceaccount.com
API=synmon-api@$PROJECT.iam.gserviceaccount.com
g() { gcloud --project "$PROJECT" "$@"; }

orchestrator() {
  echo "== APIs"
  g services enable container.googleapis.com cloudkms.googleapis.com secretmanager.googleapis.com \
    artifactregistry.googleapis.com sqladmin.googleapis.com firestore.googleapis.com iamcredentials.googleapis.com
  echo "   GKE: create an Autopilot cluster (Workload Identity + Dataplane V2 built in), e.g."
  echo "   gcloud container clusters create-auto synmon --region $REGION --enable-private-nodes --project $PROJECT"

  echo "== Artifact Registry (vulnerability scanning on)"
  g artifacts repositories create synmon --repository-format=docker --location="$REGION" >/dev/null 2>&1 || true

  echo "== Cloud KMS key for the master key (90-day rotation)"
  g kms keyrings create synmon --location "$REGION" >/dev/null 2>&1 || true
  g kms keys create master --keyring synmon --location "$REGION" --purpose encryption \
    --rotation-period 90d --next-rotation-time "$(date -u -d '+90 days' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+90d +%Y-%m-%dT%H:%M:%SZ)" >/dev/null 2>&1 || true
  KEY=projects/$PROJECT/locations/$REGION/keyRings/synmon/cryptoKeys/master

  echo "== Service accounts + Workload Identity bindings"
  for sa in synmon-orchestrator synmon-api; do
    g iam service-accounts create "$sa" --display-name "$sa" >/dev/null 2>&1 || true
    g iam service-accounts add-iam-policy-binding "$sa@$PROJECT.iam.gserviceaccount.com" \
      --role roles/iam.workloadIdentityUser --member "serviceAccount:$PROJECT.svc.id.goog[$NS/$sa]" >/dev/null
    g kms keys add-iam-policy-binding master --keyring synmon --location "$REGION" \
      --member "serviceAccount:$sa@$PROJECT.iam.gserviceaccount.com" --role roles/cloudkms.cryptoKeyDecrypter >/dev/null
    if [ "$STORE" = firestore ]; then
      g projects add-iam-policy-binding "$PROJECT" --member "serviceAccount:$sa@$PROJECT.iam.gserviceaccount.com" --role roles/datastore.user --condition=None >/dev/null
    else
      for r in roles/cloudsql.client roles/cloudsql.instanceUser; do
        g projects add-iam-policy-binding "$PROJECT" --member "serviceAccount:$sa@$PROJECT.iam.gserviceaccount.com" --role "$r" --condition=None >/dev/null
      done
    fi
  done

  if [ "$STORE" = firestore ]; then
    echo "== Firestore (Native mode)"
    g firestore databases create --location="$REGION" --type=firestore-native >/dev/null 2>&1 || echo "   (database exists)"
  else
    : "${SQL_INSTANCE:?set SQL_INSTANCE (Cloud SQL instance with cloudsql.iam_authentication=on)}"
    echo "== Cloud SQL IAM users"
    for sa in synmon-orchestrator synmon-api; do
      g sql users create "$sa@$PROJECT.iam" --instance="$SQL_INSTANCE" --type=cloud_iam_service_account >/dev/null 2>&1 || true
    done
    echo "   as postgres: GRANT ALL ON DATABASE synmon TO \"synmon-orchestrator@$PROJECT.iam\", \"synmon-api@$PROJECT.iam\";"
  fi

  echo "== Master key (wrapped by Cloud KMS), center CA, Secret Manager"
  eval "$(synmon keygen --kms "gcp-kms:$KEY")"
  [ -f ca/center-ca.key ] || synmon ca-init ca
  jq -n --arg k "$SYNMON_MASTER_KEY_WRAPPED" --arg a "$(openssl rand -base64 32)" --arg i "$(openssl rand -base64 32)" \
    '{SYNMON_MASTER_KEY_WRAPPED:$k, SYNMON_ADMIN_TOKEN:$a, SYNMON_INTERNAL_TOKEN:$i}' \
    | { g secrets create synmon-orchestrator --data-file=- >/dev/null 2>&1 || g secrets versions add synmon-orchestrator --data-file=- >/dev/null; }
  jq -n --rawfile crt ca/center-ca.crt --rawfile key ca/center-ca.key '{crt:$crt, key:$key}' \
    | { g secrets create synmon-center-ca --data-file=- >/dev/null 2>&1 || g secrets versions add synmon-center-ca --data-file=- >/dev/null; }
  for s in synmon-orchestrator synmon-center-ca; do
    g secrets add-iam-policy-binding "$s" --member "serviceAccount:$API" --role roles/secretmanager.secretAccessor >/dev/null
  done
  g secrets add-iam-policy-binding synmon-orchestrator --member "serviceAccount:$ORCH" --role roles/secretmanager.secretAccessor >/dev/null
  shred -u ca/center-ca.key 2>/dev/null || rm -f ca/center-ca.key
  echo
  echo "Next: SYNMON_MASTER_KEY_KMS=gcp-kms:$KEY in deploy/kubernetes/overlays/gcp, then"
  echo "  kubectl apply -k deploy/kubernetes/overlays/gcp"
}

target() {
  TP=${TARGET_PROJECT:-$PROJECT}
  echo "== Let $API read cluster endpoints in $TP (Kubernetes RBAC grants the rest)"
  gcloud projects add-iam-policy-binding "$TP" --member "serviceAccount:$API" --role roles/container.clusterViewer --condition=None >/dev/null
  echo "In each target cluster apply deploy/kubernetes/target-cluster/deployer-rbac.yaml with the subject changed to:"
  echo "  - {apiGroup: rbac.authorization.k8s.io, kind: User, name: $API}"
  echo "Register: {\"provider\":\"gcp\",\"cluster\":\"<name>\",\"region\":\"<location>\",\"project\":\"$TP\",\"credentials\":{\"source\":\"workload\"}}"
}

case "${1:-}" in
  orchestrator) orchestrator ;;
  target) target ;;
  *) echo "usage: $0 orchestrator|target" >&2; exit 2 ;;
esac
