#!/usr/bin/env bash
# One-time Azure set-up for the synmon orchestrator on AKS (Workload
# Identity, Key Vault, ACR, PostgreSQL Entra auth or Cosmos DB) and for
# clusters that receive centers.
#
#   RG=synmon-prod LOCATION=westeurope AKS=synmon KV=synmon-prod-kv ACR=synmonprod STORE=postgres ./setup.sh orchestrator
#   RG=centers TARGET_AKS=centers-weu ./setup.sh target
#
# Needs: az CLI (with aks-preview not required), kubectl, jq and the synmon binary.
set -euo pipefail
: "${RG:?set RG}"
NS=${NS:-synmon}
STORE=${STORE:-postgres}   # postgres (flexible server, Entra ID auth) | cosmos
SUB=$(az account show --query id -o tsv)

identity() { # name -> principal id
  az identity create -g "$RG" -n "$1" >/dev/null
  az identity show -g "$RG" -n "$1" --query principalId -o tsv
}

orchestrator() {
  : "${AKS:?set AKS}" "${KV:?set KV}" "${ACR:?set ACR}" "${LOCATION:?set LOCATION}"
  echo "== AKS: OIDC issuer, Workload Identity, app routing, attach ACR"
  az aks update -g "$RG" -n "$AKS" --enable-oidc-issuer --enable-workload-identity >/dev/null
  az aks approuting enable -g "$RG" -n "$AKS" >/dev/null 2>&1 || true
  az acr create -g "$RG" -n "$ACR" --sku Premium >/dev/null 2>&1 || true
  az aks update -g "$RG" -n "$AKS" --attach-acr "$ACR" >/dev/null
  echo "   the cluster needs --network-policy cilium|azure and Entra ID integration (set at creation)"
  ISSUER=$(az aks show -g "$RG" -n "$AKS" --query oidcIssuerProfile.issuerUrl -o tsv)

  echo "== Key Vault (RBAC mode, purge protection) and the master wrapping key"
  az keyvault create -g "$RG" -n "$KV" -l "$LOCATION" --enable-rbac-authorization true --enable-purge-protection true >/dev/null 2>&1 || true
  KV_ID=$(az keyvault show -n "$KV" --query id -o tsv)
  az keyvault key create --vault-name "$KV" -n synmon-master --kty RSA --size 3072 --ops wrapKey unwrapKey >/dev/null 2>&1 || true

  echo "== Managed identities federated with the service accounts"
  for sa in synmon-orchestrator synmon-api; do
    pid=$(identity "$sa")
    az identity federated-credential create -g "$RG" --identity-name "$sa" --name "$AKS-$sa" --issuer "$ISSUER" \
      --subject "system:serviceaccount:$NS:$sa" --audiences api://AzureADTokenExchange >/dev/null 2>&1 || true
    for role in "Key Vault Crypto User" "Key Vault Secrets User"; do
      az role assignment create --assignee-object-id "$pid" --assignee-principal-type ServicePrincipal --role "$role" --scope "$KV_ID" >/dev/null 2>&1 || true
    done
    if [ "$STORE" = cosmos ]; then
      : "${COSMOS:?set COSMOS (account name)}"
      az cosmosdb sql role assignment create -g "$RG" --account-name "$COSMOS" --role-definition-name "Cosmos DB Built-in Data Contributor" \
        --principal-id "$pid" --scope "/" >/dev/null 2>&1 || true
    fi
    echo "   $sa client id: $(az identity show -g "$RG" -n "$sa" --query clientId -o tsv)  (put into overlays/azure)"
  done

  if [ "$STORE" = cosmos ]; then
    echo "== Cosmos DB container (partition key /pk), local auth disabled"
    az cosmosdb sql database create -g "$RG" --account-name "$COSMOS" -n synmon >/dev/null 2>&1 || true
    az cosmosdb sql container create -g "$RG" --account-name "$COSMOS" --database-name synmon -n synmon --partition-key-path /pk >/dev/null 2>&1 || true
    az resource update -g "$RG" -n "$COSMOS" --resource-type Microsoft.DocumentDB/databaseAccounts --set properties.disableLocalAuth=true >/dev/null
  else
    echo "== Azure Database for PostgreSQL flexible server with Entra ID auth: as the Entra admin run"
    echo "     select * from pgaadauth_create_principal('synmon-orchestrator', false, false);"
    echo "     select * from pgaadauth_create_principal('synmon-api', false, false);"
    echo "   SYNMON_DATABASE_URL=postgres://synmon-orchestrator@<server>.postgres.database.azure.com:5432/synmon?sslmode=verify-full"
  fi

  echo "== Master key (wrapped by Key Vault), center CA, secrets in Key Vault"
  eval "$(synmon keygen --kms "azure-kv:https://$KV.vault.azure.net/keys/synmon-master")"
  [ -f ca/center-ca.key ] || synmon ca-init ca
  az keyvault secret set --vault-name "$KV" -n synmon-master-key-wrapped --value "$SYNMON_MASTER_KEY_WRAPPED" >/dev/null
  az keyvault secret set --vault-name "$KV" -n synmon-admin-token --value "$(openssl rand -base64 32)" >/dev/null
  az keyvault secret set --vault-name "$KV" -n synmon-internal-token --value "$(openssl rand -base64 32)" >/dev/null
  az keyvault secret set --vault-name "$KV" -n synmon-center-ca-crt --file ca/center-ca.crt >/dev/null
  az keyvault secret set --vault-name "$KV" -n synmon-center-ca-key --file ca/center-ca.key >/dev/null
  shred -u ca/center-ca.key 2>/dev/null || rm -f ca/center-ca.key
  echo
  echo "Next: fill overlays/azure (client ids, vault), sync the secrets with the Secrets Store CSI"
  echo "driver or External Secrets, then: kubectl apply -k deploy/kubernetes/overlays/azure"
}

target() {
  : "${TARGET_AKS:?set TARGET_AKS}"
  API_RG=${API_RG:-$RG}
  API_PID=$(az identity show -g "$API_RG" -n synmon-api --query principalId -o tsv)
  AKS_ID=$(az aks show -g "$RG" -n "$TARGET_AKS" --query id -o tsv)
  echo "== synmon-api may list user credentials of $TARGET_AKS"
  az role assignment create --assignee-object-id "$API_PID" --assignee-principal-type ServicePrincipal \
    --role "Azure Kubernetes Service Cluster User Role" --scope "$AKS_ID" >/dev/null 2>&1 || true
  echo "In $TARGET_AKS (Entra ID + Kubernetes RBAC) apply deploy/kubernetes/target-cluster/deployer-rbac.yaml"
  echo "with the subject: {apiGroup: rbac.authorization.k8s.io, kind: User, name: $API_PID}"
  echo "(with Azure RBAC for Kubernetes instead: assign 'Azure Kubernetes Service RBAC Writer' to $API_PID)"
  echo "Register: {\"provider\":\"azure\",\"cluster\":\"$TARGET_AKS\",\"resourceGroup\":\"$RG\",\"subscription\":\"$SUB\",\"credentials\":{\"source\":\"workload\"}}"
}

case "${1:-}" in
  orchestrator) orchestrator ;;
  target) target ;;
  *) echo "usage: $0 orchestrator|target" >&2; exit 2 ;;
esac
