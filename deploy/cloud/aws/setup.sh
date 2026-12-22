#!/usr/bin/env bash
# One-time AWS set-up for the synmon orchestrator on EKS (IRSA, KMS, ECR,
# Secrets Manager, optional DynamoDB) and for clusters that receive centers.
# Read it before running; every step is idempotent enough to re-run.
#
#   REGION=eu-west-1 CLUSTER=synmon-prod STORE=postgres ./setup.sh orchestrator
#   REGION=eu-west-1 TARGET_CLUSTER=centers-eu ./setup.sh target   # per center cluster
#
# Needs: aws CLI v2, eksctl, kubectl, jq, and the synmon binary (for keygen / ca-init).
set -euo pipefail
: "${REGION:?set REGION}"
NS=${NS:-synmon}
STORE=${STORE:-postgres}            # postgres (Aurora/RDS with IAM auth) | dynamodb
DB_USER=${DB_USER:-synmon}
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
API_ROLE=${API_ROLE:-synmon-api}
ORCH_ROLE=${ORCH_ROLE:-synmon-orchestrator}

policy_orchestrator() { # $1 = KMS key ARN
  local db
  if [ "$STORE" = dynamodb ]; then
    db='{"Effect":"Allow","Action":["dynamodb:GetItem","dynamodb:PutItem","dynamodb:DeleteItem","dynamodb:Query","dynamodb:DescribeTable"],"Resource":"arn:aws:dynamodb:'"$REGION:$ACCOUNT"':table/synmon"}'
  else
    db='{"Effect":"Allow","Action":"rds-db:connect","Resource":"arn:aws:rds-db:'"$REGION:$ACCOUNT"':dbuser:*/'"$DB_USER"'"}'
  fi
  cat <<JSON
{"Version":"2012-10-17","Statement":[
  {"Effect":"Allow","Action":"kms:Decrypt","Resource":"$1"},
  {"Effect":"Allow","Action":"secretsmanager:GetSecretValue","Resource":"arn:aws:secretsmanager:$REGION:$ACCOUNT:secret:synmon/*"},
  $db
]}
JSON
}

trust_irsa() { # $1 = service account
  local issuer; issuer=$(aws eks describe-cluster --name "$CLUSTER" --region "$REGION" --query cluster.identity.oidc.issuer --output text | sed 's#https://##')
  cat <<JSON
{"Version":"2012-10-17","Statement":[{"Effect":"Allow",
  "Principal":{"Federated":"arn:aws:iam::$ACCOUNT:oidc-provider/$issuer"},
  "Action":"sts:AssumeRoleWithWebIdentity",
  "Condition":{"StringEquals":{"$issuer:sub":"system:serviceaccount:$NS:$1","$issuer:aud":"sts.amazonaws.com"}}}]}
JSON
}

role() { # name, service account, policy json
  aws iam create-role --role-name "$1" --assume-role-policy-document "$(trust_irsa "$2")" >/dev/null 2>&1 \
    || aws iam update-assume-role-policy --role-name "$1" --policy-document "$(trust_irsa "$2")"
  aws iam put-role-policy --role-name "$1" --policy-name synmon --policy-document "$3"
  echo "role arn:aws:iam::$ACCOUNT:role/$1 -> serviceaccount $NS/$2"
}

orchestrator() {
  : "${CLUSTER:?set CLUSTER (the EKS cluster running the orchestrator)}"
  echo "== OIDC provider (IRSA), VPC CNI network policy, load balancer controller"
  eksctl utils associate-iam-oidc-provider --cluster "$CLUSTER" --region "$REGION" --approve
  aws eks update-addon --cluster-name "$CLUSTER" --region "$REGION" --addon-name vpc-cni \
    --configuration-values '{"enableNetworkPolicy":"true"}' --resolve-conflicts OVERWRITE >/dev/null || true
  echo "   install the AWS Load Balancer Controller if missing: https://docs.aws.amazon.com/eks/latest/userguide/lbc-helm.html"

  echo "== KMS key for the master key"
  KEY_ARN=$(aws kms describe-key --region "$REGION" --key-id alias/synmon-master --query KeyMetadata.Arn --output text 2>/dev/null || true)
  if [ -z "$KEY_ARN" ] || [ "$KEY_ARN" = None ]; then
    KEY_ARN=$(aws kms create-key --region "$REGION" --description "synmon master key wrapping" --query KeyMetadata.Arn --output text)
    aws kms create-alias --region "$REGION" --alias-name alias/synmon-master --target-key-id "$KEY_ARN"
    aws kms enable-key-rotation --region "$REGION" --key-id "$KEY_ARN"
  fi
  echo "   $KEY_ARN"

  echo "== ECR repositories (scan on push, KMS encryption, immutable tags)"
  for r in orchestrator ui monitoring-center; do
    aws ecr create-repository --region "$REGION" --repository-name "synmon/$r" --image-tag-mutability IMMUTABLE \
      --image-scanning-configuration scanOnPush=true --encryption-configuration encryptionType=KMS >/dev/null 2>&1 || true
  done

  if [ "$STORE" = dynamodb ]; then
    echo "== DynamoDB table synmon (on-demand, KMS, point-in-time recovery)"
    aws dynamodb create-table --region "$REGION" --table-name synmon \
      --attribute-definitions AttributeName=pk,AttributeType=S AttributeName=sk,AttributeType=S \
      --key-schema AttributeName=pk,KeyType=HASH AttributeName=sk,KeyType=RANGE \
      --billing-mode PAY_PER_REQUEST --sse-specification Enabled=true,SSEType=KMS >/dev/null 2>&1 || true
    aws dynamodb wait table-exists --region "$REGION" --table-name synmon
    aws dynamodb update-continuous-backups --region "$REGION" --table-name synmon \
      --point-in-time-recovery-specification PointInTimeRecoveryEnabled=true >/dev/null
  else
    echo "== Aurora / RDS PostgreSQL: enable IAM database authentication on the cluster, then as the master user:"
    echo "     CREATE ROLE $DB_USER LOGIN; GRANT rds_iam TO $DB_USER; GRANT ALL ON DATABASE synmon TO $DB_USER;"
    echo "   SYNMON_DATABASE_URL=postgres://$DB_USER@<cluster-endpoint>:5432/synmon?sslmode=verify-full&sslrootcert=/etc/ssl/rds/global-bundle.pem"
  fi

  echo "== IAM roles for the service accounts"
  role "$ORCH_ROLE" synmon-orchestrator "$(policy_orchestrator "$KEY_ARN")"
  api_policy=$(policy_orchestrator "$KEY_ARN" | jq '.Statement += [
    {"Effect":"Allow","Action":"eks:DescribeCluster","Resource":"arn:aws:eks:*:'"$ACCOUNT"':cluster/*"},
    {"Effect":"Allow","Action":"sts:AssumeRole","Resource":"arn:aws:iam::*:role/synmon-deployer"}]')
  role "$API_ROLE" synmon-api "$api_policy"

  echo "== Master key (wrapped by KMS) and the center CA"
  eval "$(synmon keygen --kms "aws-kms:$KEY_ARN")"
  [ -f ca/center-ca.key ] || synmon ca-init ca
  ADMIN=$(openssl rand -base64 32); INTERNAL=$(openssl rand -base64 32)
  secret=$(jq -n --arg k "$SYNMON_MASTER_KEY_WRAPPED" --arg a "$ADMIN" --arg i "$INTERNAL" --arg d "${SYNMON_DATABASE_URL:-}" \
    '{SYNMON_MASTER_KEY_WRAPPED:$k, SYNMON_ADMIN_TOKEN:$a, SYNMON_INTERNAL_TOKEN:$i, SYNMON_DATABASE_URL:$d}')
  aws secretsmanager create-secret --region "$REGION" --name synmon/orchestrator --secret-string "$secret" >/dev/null 2>&1 \
    || aws secretsmanager put-secret-value --region "$REGION" --secret-id synmon/orchestrator --secret-string "$secret" >/dev/null
  ca=$(jq -n --rawfile crt ca/center-ca.crt --rawfile key ca/center-ca.key '{crt:$crt, key:$key}')
  aws secretsmanager create-secret --region "$REGION" --name synmon/center-ca --secret-string "$ca" >/dev/null 2>&1 \
    || aws secretsmanager put-secret-value --region "$REGION" --secret-id synmon/center-ca --secret-string "$ca" >/dev/null
  shred -u ca/center-ca.key 2>/dev/null || rm -f ca/center-ca.key
  echo "   secrets synmon/orchestrator and synmon/center-ca stored; the local CA key was removed"
  echo
  echo "Next: put $KEY_ARN and the role ARNs into deploy/kubernetes/overlays/aws, enable"
  echo "external-secrets.example.yaml (or create the Kubernetes secrets yourself), then:"
  echo "  kubectl apply -k deploy/kubernetes/overlays/aws"
}

target() {
  : "${TARGET_CLUSTER:?set TARGET_CLUSTER (cluster that will run monitoring centers)}"
  PRINCIPAL=${PRINCIPAL:-arn:aws:iam::$ACCOUNT:role/$API_ROLE}
  echo "== EKS access entry for $PRINCIPAL in $TARGET_CLUSTER (group synmon-deployers)"
  aws eks create-access-entry --region "$REGION" --cluster-name "$TARGET_CLUSTER" --principal-arn "$PRINCIPAL" \
    --kubernetes-groups synmon-deployers >/dev/null 2>&1 || echo "   (access entry exists)"
  aws eks update-addon --cluster-name "$TARGET_CLUSTER" --region "$REGION" --addon-name vpc-cni \
    --configuration-values '{"enableNetworkPolicy":"true"}' --resolve-conflicts OVERWRITE >/dev/null || true
  echo "== RBAC (run with a kubeconfig for $TARGET_CLUSTER)"
  echo "  kubectl apply -f deploy/kubernetes/target-cluster/deployer-rbac.yaml"
  echo "Register it in synmon:"
  echo "  curl -XPUT \$SYNMON_API/v1/deploy/targets/$TARGET_CLUSTER -H \"Authorization: Bearer \$SYNMON_TOKEN\" \\"
  echo "    -d '{\"provider\":\"aws\",\"cluster\":\"$TARGET_CLUSTER\",\"region\":\"$REGION\",\"credentials\":{\"source\":\"workload\"}}'"
  echo "Cross-account: create role synmon-deployer in the target account trusting $PRINCIPAL (with an ExternalId),"
  echo "use it as PRINCIPAL here and set credentials.roleArn / externalId on the target."
}

case "${1:-}" in
  orchestrator) orchestrator ;;
  target) target ;;
  *) echo "usage: $0 orchestrator|target" >&2; exit 2 ;;
esac
