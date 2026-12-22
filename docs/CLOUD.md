# synmon-aas on public cloud (AWS, Google Cloud, Azure)

This guide covers four additions:

1. **Run the orchestrator on Kubernetes** in Amazon EKS, Google GKE or Azure AKS.
2. **Deploy monitoring centers to cloud Kubernetes from the orchestrator.** The new deployer builds a deployment package for a center and either applies it to a registered cluster or hands it over as a file.
3. **Onboard a center on a public cloud in one step.** One call registers the center, issues its key and client certificate, deploys the workers and reports the rollout.
4. **Security and persistence adapted to public cloud.** This covers workload identity, KMS-wrapped keys, cloud secret managers, OIDC sign-in, egress control, managed PostgreSQL with IAM auth, and DynamoDB, Firestore or Cosmos DB as an alternative to PostgreSQL.

The OpenShift deployment (`deploy/openshift`) is unchanged and remains supported.

```
            ┌──────────────── orchestrator (EKS / GKE / AKS, primary + DR region) ───────────────┐
 people ──► │ Ingress (ALB / GCLB / App Routing) ─► ui ─► api ──┬─ deployer ──► target clusters   │
 (OIDC)     │                                                    │   (EKS token / GCP OAuth /     │
            │ L4 LB (mTLS passthrough) ─► liaison-a/b            │    Entra ID, server-side apply)│
            │ scheduler · reporter · secrets · cost              └─ center CA (client certs)      │
            │ store: RDS/Aurora · Cloud SQL · Azure PG (IAM auth) │ DynamoDB · Firestore · Cosmos │
            │ master key wrapped by KMS / Cloud KMS / Key Vault; secrets from SM / GSM / Key Vault  │
            └──────────────────────────────────────────────────────────────────────────────────────┘
                  ▲ outbound HTTPS + mTLS + HMAC
   monitoring centers: EKS / GKE / AKS namespaces (deployed by synmon), OpenShift, VMs
```

The orchestrator still has a single third-party Go module (the PostgreSQL driver). The AWS SigV4, GCP OAuth, Entra ID, KMS, DynamoDB, Firestore, Cosmos DB and Kubernetes clients are written with the standard library in `orchestrator/internal/cloud`, `internal/store/kvstore` and `internal/deploy`. The release stays one small static binary, and there is no SDK supply chain to patch.

---

## 1. Run the orchestrator on EKS, GKE or AKS

```
deploy/kubernetes/
  base/                     the OpenShift base, minus Routes and OpenShift-specific policies, plus
                            ServiceAccounts, an Ingress for the UI, one L4 LoadBalancer per liaison
  overlays/aws|gcp|azure/   identity, ingress, load balancer, store and KMS settings per cloud
  monitoring-center/        static center manifests (if you don't let synmon deploy)
  target-cluster/           RBAC for clusters that receive monitoring centers
  database/                 CloudNativePG examples with workload-identity backups
deploy/cloud/
  aws|gcp|azure/setup.sh    one-time cloud set-up (identities, KMS, registry, store, secrets)
  onboard-center.sh         one-step onboarding from a shell
  push-images.sh            multi-arch build and push with SBOM and provenance
```

Steps for each cloud:

1. **Create or choose the cluster.**
   - EKS: install the AWS Load Balancer Controller and turn on the VPC CNI network policy.
   - GKE: use Autopilot, or Standard with Workload Identity and Dataplane V2.
   - AKS: create it with Entra ID integration, the OIDC issuer, Workload Identity, `--network-policy cilium|azure` and the app routing add-on.
2. **Run the setup script:**
   ```bash
   REGION=eu-west-1 CLUSTER=synmon-prod STORE=postgres deploy/cloud/aws/setup.sh orchestrator
   PROJECT=synmon-prod REGION=europe-west4 STORE=firestore deploy/cloud/gcp/setup.sh orchestrator
   RG=synmon-prod LOCATION=westeurope AKS=synmon KV=synmon-prod-kv ACR=synmonprod STORE=cosmos COSMOS=synmon-prod deploy/cloud/azure/setup.sh orchestrator
   ```
   Each script does four things:
   - creates the two cloud identities (`synmon-orchestrator`, `synmon-api`) and federates them with the Kubernetes service accounts of the same names;
   - creates the KMS key, the registry and the store;
   - generates a master key that is stored only wrapped by KMS;
   - creates the center CA. The CA key goes straight into the cloud secret store, and the local copy is deleted.
3. **Push the images:** `deploy/cloud/push-images.sh <registry>/synmon 0.3.0`. Pin the printed digests in the overlay.
4. **Fill in the overlay:** account, project or tenant IDs, role ARNs or client IDs, domain, certificate, allow-lists, liaison URLs. Sync the secrets with the External Secrets Operator or the Secrets Store CSI driver; `overlays/aws/external-secrets.example.yaml` is an example. Then:
   ```bash
   kubectl apply -k deploy/kubernetes/overlays/aws
   ```
5. **Point DNS** for the UI host and for `liaison-a`/`liaison-b` at the load balancers. Workers list every liaison URL of both sites in `SYNMON_CONTROLLERS`, as before.

**DR (COB) site:** copy the overlay for a second region and set `SYNMON_SITE=dr`. Leader election, takeover and failback work exactly as on OpenShift. The store has to be shared by both sites:

| Store | DR set-up |
|---|---|
| Aurora PostgreSQL | Global Database |
| Cloud SQL | Cross-region replica |
| Azure PostgreSQL | Geo-replica |
| DynamoDB | Global table |
| Firestore | Multi-region location |
| Cosmos DB | Multi-region writes off, automatic failover on |

---

## 2. Persistence on public cloud

| `SYNMON_STORE` | Backend | Authentication | Notes |
|---|---|---|---|
| `postgres` (default when `SYNMON_DATABASE_URL` is set) | Aurora / RDS PostgreSQL, Cloud SQL / AlloyDB, Azure Database for PostgreSQL, CloudNativePG | `SYNMON_DB_AUTH=aws-iam` / `gcp-iam` / `azure-ad`: passwordless, a fresh token for every connection. `password` keeps a password in the DSN | Same schema and behaviour as before. Lease times use the database clock. Token auth requires TLS (`sslmode=verify-full` is the default; `disable` is refused) |
| `dynamodb` | Amazon DynamoDB, one table (`pk`/`sk`) | IRSA / Pod Identity (SigV4) | `deploy/cloud/aws/setup.sh` creates it on-demand, KMS-encrypted, with point-in-time recovery. `AWS_ENDPOINT_URL_DYNAMODB` works with DynamoDB Local |
| `firestore` | Firestore Native mode, one collection per kind (`synmon_*`) | GKE Workload Identity (OAuth) | Uses only automatic single-field indexes |
| `cosmos` | Cosmos DB for NoSQL, one container, partition key `/pk` | Entra ID with the "Cosmos DB Built-in Data Contributor" role. `SYNMON_COSMOS_KEY` exists for tests; disable local auth in production | |
| `memory` | in-process | — | `synmon all` only (development) |

### How the key-value store works

The key-value backends implement the full store contract over five operations: get, conditional put, conditional delete, prefix list and ping.

- **Atomic transitions** are compare-and-swap loops on the item version (DynamoDB condition expressions, Firestore `updateTime` preconditions, Cosmos DB `If-Match`). These transitions are claiming a run, taking a leadership lease and bumping a job version, so two orchestrator instances can never both win.
- **Small index items** keep the hot paths cheap: the per-center hand-off queue, runs that hold a worker lease, the reporting outbox and job names.

### Trade-offs compared with PostgreSQL

- Listing run history scans the runs. Keep `SYNMON_RUN_RETENTION` reasonable (the default is 7 days).
- Lease expiry uses each orchestrator's own clock. Cloud nodes run NTP, so this is normally fine.
- Large check results count against item limits (400 KB on DynamoDB, 1 MiB on Firestore, 2 MB on Cosmos DB). Very large UI journeys belong on PostgreSQL.

### Tests

The end-to-end flow tests run against both the in-memory store and the key-value store logic (`internal/flow_kv_test.go`). Each backend passes the same conformance suite against an HTTP fake that enforces its conditional-write rules (`internal/store/kvstore/kv_test.go`).

---

## 3. Security on public cloud

| Area | What changed |
|---|---|
| **Cloud identity** | No cloud keys anywhere by default. The orchestrator uses IRSA or EKS Pod Identity, GKE Workload Identity, or Azure Workload Identity (federated token, or managed identity through IMDS). This identity reaches the database, KMS, the secret managers and the target clusters. `synmon-api` (deploys, signs certificates) and `synmon-orchestrator` (everything else) are separate identities with separate permissions |
| **Master key** | `synmon keygen --kms aws-kms:…\|gcp-kms:…\|azure-kv:…` prints the key wrapped by the cloud KMS. Only `SYNMON_MASTER_KEY_WRAPPED` is stored, and it is unwrapped in memory at start-up. Rotating the KMS key does not require re-encrypting data. The plain `SYNMON_MASTER_KEY` still works on-premises |
| **Secret references** | Besides internal secrets and `vault:`, jobs and deploy targets can reference `aws-sm:<id>[#field]`, `gcp-sm:projects/<p>/secrets/<s>[/versions/<v>][#field]` and `azure-kv:https://<vault>.vault.azure.net/secrets/<name>[#field]`. These are read with workload identity and cached for 5 minutes. Turn them off with `SYNMON_CLOUD_SECRETS=false` |
| **People** | The management API accepts OIDC tokens (RS256) from Cognito, Google, Entra ID, Okta, Keycloak and others: `SYNMON_OIDC_ISSUER`, `SYNMON_OIDC_AUDIENCE`, `SYNMON_OIDC_ADMIN_GROUP` (App owner group, default `synthetic_monitoring_app_owner`) with `SYNMON_OIDC_GROUP_CLAIM`. The UI signs in with authorization code + PKCE (set `OIDC_CONNECT_SRC` on the UI container to the provider's origin). Tenant users get client admin or BU roles from the ORG claim and their groups ([TENANCY.md](TENANCY.md)). The admin token becomes optional. Every deploy, export and target change is audit-logged with the caller's identity. End-user tokens are never accepted on the internal `/internal/v1/resolve` endpoint, which with OIDC on is closed unless `SYNMON_INTERNAL_TOKEN` is set |
| **Centers ↔ liaison** | The mTLS + HMAC protocol is unchanged. A built-in **center CA** (`synmon ca-init`) issues a client certificate per center during onboarding (ECDSA P-256, CN and SAN = center name, 90 days by default, `SYNMON_CENTER_CERT_TTL`). The cloud base sets `SYNMON_REQUIRE_CLIENT_CERT=true`. Liaisons sit behind L4 load balancers in passthrough mode with `loadBalancerSourceRanges`, so TLS ends in the pod |
| **UI exposure** | Each cloud has its own TLS settings, an IP allow-list and an optional sign-in proxy in front of the UI: <br>• **AWS:** ALB with a TLS 1.3 policy, HTTPS only, `inbound-cidrs` and WAF. <br>• **GCP:** GCLB with a managed certificate, HTTPS redirect, Cloud Armor allow-list and optional IAP. <br>• **Azure:** app routing NGINX with a Key Vault certificate and `whitelist-source-range` |
| **SSRF / metadata** | Check jobs run user-supplied URLs, and on a cloud node the instance metadata service hands out credentials. Two layers block it. The worker refuses link-local and metadata destinations when it resolves names (`169.254.0.0/16`, `fd00:ec2::254`, `metadata.google.internal` and so on), on every redirect hop and for UI `goto` steps (`SYNMON_BLOCK_METADATA`, on by default). The center's NetworkPolicy also blocks `169.254.0.0/16` at the network level, which covers the browser's sub-requests |
| **Workload hardening** | Center namespaces enforce Pod Security **restricted**. The worker image now runs as numeric uid 10001: plain Kubernetes cannot verify `runAsNonRoot` for a named user, which only worked on OpenShift because OpenShift assigns a random UID. Workers run with a read-only root filesystem, `/tmp` and `/dev/shm` as emptyDirs, all capabilities dropped, seccomp `RuntimeDefault`, no service-account token, zone spread, a PDB, and ingress allowed only on the metrics port |
| **Deployer least privilege** | `target-cluster/deployer-rbac.yaml` grants only the kinds a package contains. A namespaced variant is included. The identity is mapped to the cluster with an EKS access entry, a GKE IAM user binding or an Entra ID group. `SYNMON_DEPLOY_ALLOWED_TARGETS` limits the API servers the deployer may contact. The deployer validates TLS against the cluster CA it discovers |
| **Credentials in packages** | Packages contain the center key and client key only when needed (onboarding package mode, or `includeCredentials`). They are marked as such and served with `no-store`. History and previews never contain key material. `externalSecret: true` leaves the Secret to the External Secrets Operator or the Secrets Store CSI driver |
| **Data at rest and in transit** | The setup scripts create KMS-encrypted ECR repositories and DynamoDB tables, Key Vault with purge protection, and 90-day Cloud KMS rotation. Database token authentication requires TLS |

---

## 4. Deploy targets and the deployer (API)

A **target** is a Kubernetes cluster that can receive monitoring centers.

```bash
# Amazon EKS, orchestrator's own identity, cross-account role
curl -XPUT $API/v1/deploy/targets/eks-eu -H "Authorization: Bearer $T" -d '{
  "provider": "aws", "cluster": "centers-eu", "region": "eu-west-1",
  "registry": "111122223333.dkr.ecr.eu-west-1.amazonaws.com/synmon",
  "credentials": {"source": "workload", "roleArn": "arn:aws:iam::444455556666:role/synmon-deployer", "externalId": "synmon"},
  "defaults": {"replicas": 3, "spotNodes": true}}'

# Google GKE (private control plane endpoint)
curl -XPUT $API/v1/deploy/targets/gke-asia -d '{"provider":"gcp","cluster":"centers","region":"asia-south1","project":"centers-prod","privateEndpoint":true,"credentials":{"source":"workload"}}' ...

# Azure AKS with an app registration whose secret is in Key Vault
curl -XPUT $API/v1/deploy/targets/aks-weu -d '{"provider":"azure","cluster":"centers-weu","resourceGroup":"centers","subscription":"<sub>",
  "credentials":{"source":"secrets","tenantId":"<t>","clientId":"<c>","clientSecretSecret":"azure-kv:https://synmon-kv.vault.azure.net/secrets/deployer"}}' ...

# Any other cluster: API server URL, CA and a service-account token secret
curl -XPUT $API/v1/deploy/targets/onprem -d '{"provider":"kubernetes","endpoint":"https://k8s.example.com:6443","caData":"<base64 PEM>","credentials":{"tokenSecret":"onprem-deployer-token"}}' ...

curl -XPOST $API/v1/deploy/targets/eks-eu/test   # credentials, API server reachability, RBAC (server-side dry run)
```

### How the deployer reaches a cluster

| Provider | Discovery (endpoint + CA) | Token for the API server |
|---|---|---|
| aws | `eks:DescribeCluster` (SigV4) | Presigned STS `GetCallerIdentity` (the `aws eks get-token` format). Optional `sts:AssumeRole` first |
| gcp | `container.clusters.get` (public or private endpoint) | OAuth access token from the service account |
| azure | `listClusterUserCredential` (public or private FQDN) | Entra ID token for the AKS server application `6dae42f8-…` |
| kubernetes | given | the stored service-account token |

Objects are written with **server-side apply** (`fieldManager=synmon-deployer`). A Namespace is applied first, then the rest. A dry run (`dryRun=All`) runs admission, including Pod Security, without changing anything.

### What a center package contains

`Namespace` (Pod Security restricted), `ServiceAccount`, `ConfigMap synmon-center`, `Secret synmon-center` (unless `externalSecret`), `Deployment synmon-worker`, `PodDisruptionBudget`, `NetworkPolicy`, and an optional `HorizontalPodAutoscaler`. A credentials hash on the pod template rolls the workers when the key or certificate changes.

Package options (per request, overriding the target's `defaults`):

| Option | Default | |
|---|---|---|
| `namespace` | `synmon-center-<center>` | |
| `image` | `SYNMON_CENTER_IMAGE`, rewritten to the target's `registry` | Pin a digest |
| `replicas` / `capacity` | 2 / 4 | `autoscale: {min, max, cpuTarget}` adds an HPA |
| `kinds` | `["api","ui"]` | |
| `cpu` / `memory` / `memoryLimit` | `1` / `2Gi` / `3Gi` | Also reported to cost tracking |
| `controllers` | `SYNMON_CENTER_CONTROLLERS` | Must be `https://` |
| `spotNodes` | false | EKS `capacityType=SPOT`, GKE Spot, AKS Spot (with toleration) |
| `workloadIdentity` | — | IRSA role ARN / GCP service account / Azure client ID for the worker pods |
| `externalSecret` | false | The Secret comes from ESO or CSI |
| `egressDenyCIDRs` | — | Add your VPC/VNet ranges so checks cannot probe internal services |
| `allowMetadata` | false | Not recommended |
| `nodeSelector`, `writableRootFS` | — | |

### Endpoints

| Endpoint | Purpose |
|---|---|
| `GET /v1/deploy/providers` | Providers, credential options, defaults |
| `GET/PUT/DELETE /v1/deploy/targets/{name}`, `POST …/{name}/test` | Targets |
| `POST /v1/deploy/package` `{center, target, options, format: yaml\|json\|script, includeCredentials}` | Download a package |
| `POST /v1/deploy/apply` `{center, target, options, dryRun}` | Deploy or update an existing center |
| `POST /v1/deploy/rotate` `{center}` | New key + certificate, redeploy where it last ran |
| `POST /v1/deploy/undeploy` `{center, target, options.namespace, deleteNamespace}` | Remove workers |
| `GET /v1/deploy/deployments[?center=&target=]`, `GET …/{id}` | History. A single deployment includes live rollout status |
| `POST /v1/onboard` | See below |

The `script` format is a plain-text bash installer: an optional `--get-credentials` (`aws eks update-kubeconfig` / `gcloud … get-credentials` / `az aks get-credentials` + `kubelogin`), then `kubectl apply --server-side` with the manifests inline, then `rollout status`. It supports `--dry-run` and `--context`. Because it is not an archive, it can be mailed or pasted where zip files are blocked, like the `recreate_*.sh` installers.

---

## 5. Onboarding a monitoring center on public cloud

**Before (OpenShift / VM):**

1. Add the center in the UI and copy the key.
2. Run openssl to issue a certificate.
3. Edit `worker.yaml`.
4. Create the secret.
5. Apply.

**Now:**

1. **Once per cluster:** run `deploy/cloud/<cloud>/setup.sh target`, apply `target-cluster/deployer-rbac.yaml` and register the target (UI: **Cloud → Add a cluster**, then **Test**).
2. **Per center:** in the UI, open **Cloud → Onboard a monitoring center**. From a shell:
   ```bash
   SYNMON_API=https://synmon.example.com SYNMON_TOKEN=$TOKEN deploy/cloud/onboard-center.sh --dry-run frankfurt eks-eu
   SYNMON_API=... SYNMON_TOKEN=... deploy/cloud/onboard-center.sh frankfurt eks-eu eu-central-1
   ```

### What onboarding does

1. Registers the center (platform `eks`/`gke`/`aks`, region from the target).
2. Generates its shared key, stored sealed with the master key.
3. Issues a client certificate from the center CA.
4. Renders the package and applies it to the target.
5. Records the deployment. Rollout progress is available from `GET /v1/deploy/deployments/{id}`, and the script polls it until the workers are ready.

The center appears on the Observability page within one poll interval.

### Other modes

- **Dry run** (`dryRun: true`) validates against the cluster, including admission, and registers nothing.
- If the apply fails, a newly created center is removed again, so a retry starts clean.
- **Unreachable cluster** (`mode: "package"`, or **Onboard, download script** in the UI): the center is registered and a credential-bearing script comes back, for someone with cluster access to run. Send it encrypted and delete it after use.
- **Existing center:** `rotate: true` on onboarding, or `POST /v1/deploy/rotate`, issues a new key and certificate and redeploys. The workers roll one at a time.
- **Move or remove:** use `apply` to another target, then `undeploy` from the old one.

---

## 6. Cost

Workers on public cloud report themselves as `eks`, `gke`, `aks` or `k8s`. They are priced from the new `k8s` section of `config/pricing.json`, per requested vCPU and GiB, plus storage per GB-month:

```
EKS/GKE/AKS hourly = replicas × (vCPU × cpuCoreHour + GiB × memoryGiBHour) + Σ PVC GB × storage ÷ 730
```

The defaults are placeholder list prices (Fargate, GKE Autopilot, an AKS D-series effective rate). Replace them with your negotiated rates. Control-plane fees and load balancers don't report themselves: add them as resources on the Cost page.

---

## 7. Configuration reference (new variables)

| Variable | Service | Meaning |
|---|---|---|
| `SYNMON_STORE` | all | `postgres` \| `dynamodb` \| `firestore` \| `cosmos` \| `memory` |
| `SYNMON_DB_AUTH` | all | `password` \| `aws-iam` \| `gcp-iam` \| `azure-ad` |
| `SYNMON_DYNAMODB_TABLE`, `SYNMON_DYNAMODB_REGION` | all | DynamoDB table (default `synmon`) and region (default `AWS_REGION`) |
| `SYNMON_FIRESTORE_PROJECT`, `_DATABASE`, `_PREFIX` | all | Firestore project (default `GOOGLE_CLOUD_PROJECT`), database `(default)`, collection prefix `synmon_` |
| `SYNMON_COSMOS_ENDPOINT`, `_DATABASE`, `_CONTAINER`, `_KEY` | all | Cosmos DB account, database and container (`synmon`), optional key |
| `SYNMON_MASTER_KEY_KMS`, `SYNMON_MASTER_KEY_WRAPPED` | all | KMS key reference and wrapped master key (instead of `SYNMON_MASTER_KEY`) |
| `SYNMON_CLOUD_SECRETS` | secrets, liaison, reporter, api | Resolve `aws-sm:` / `gcp-sm:` / `azure-kv:` (default true) |
| `SYNMON_OIDC_ISSUER`, `_AUDIENCE`, `_ADMIN_GROUP`, `_GROUP_CLAIM` | api, secrets, cost | OIDC for the management API; `_ADMIN_GROUP` is the App owner group (default `synthetic_monitoring_app_owner`) |
| `SYNMON_OIDC_CLIENT_ID`, `SYNMON_OIDC_SCOPES` | api | UI sign-in client (default: the audience) and scopes (`openid profile email`) |
| `SYNMON_TENANT_ORG_CLAIM`, `_CLIENT_ADMIN_GROUP`, `_BU_EDIT_GROUP`, `_BU_VIEW_GROUP` | api, secrets | Tenancy defaults until the App owner saves settings ([TENANCY.md](TENANCY.md)) |
| `OIDC_CONNECT_SRC` | ui container | Identity provider origin allowed in the UI's Content-Security-Policy |
| `SYNMON_CENTER_CA_CERT`, `SYNMON_CENTER_CA_KEY`, `SYNMON_CENTER_CERT_TTL` | api | Center CA for onboarding (default TTL 2160h) |
| `SYNMON_CENTER_CONTROLLERS` | api | Liaison URLs written into packages |
| `SYNMON_CENTER_IMAGE` | api | Default worker image |
| `SYNMON_CENTER_SERVER_CA` | api | PEM file with the liaison server CA shipped to workers (omit for publicly trusted certificates) |
| `SYNMON_DEPLOY_ENABLED`, `SYNMON_DEPLOY_ALLOWED_TARGETS` | api | Deployer on/off; API server host suffixes it may contact |
| `AWS_REGION`, `AWS_ENDPOINT_URL[_<SERVICE>]`, `GOOGLE_CLOUD_PROJECT`, `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, `AZURE_AUTHORITY_HOST` | all | Standard cloud variables, honoured as the SDKs do |
| `SYNMON_BLOCK_METADATA` | worker | Egress guard for metadata and link-local addresses (default true) |

New commands: `synmon keygen --kms <key>`, `synmon rewrap --to <key>` (move the master key to another KMS key without changing it) and `synmon ca-init <dir>`.

---

## 8. Troubleshooting

| Symptom | Check |
|---|---|
| Target test fails at "credentials / discovery" | Is the orchestrator's identity federated (service account annotation, trust policy subject `system:serviceaccount:synmon:synmon-api`)? Does it have `eks:DescribeCluster` / `container.clusters.get` / "AKS Cluster User Role"? |
| Target test fails at "api server" with 401 | EKS: missing access entry. GKE: IAM user not bound. AKS: cluster without Entra ID integration (local accounts only), or wrong scope |
| Target test fails at "permissions" | `deployer-rbac.yaml` not applied, or the subject doesn't match the identity |
| Apply fails with "violates PodSecurity" | A custom image running as root, or `writableRootFS` / extra volumes. The default package passes "restricted" |
| Workers `CrashLoopBackOff` with "client certificate does not match center" | The center CA certificate isn't the liaison's `SYNMON_CLIENT_CA` (`synmon-center-ca` secret in the orchestrator namespace) |
| A check fails with "egress … is blocked" | The job targets a metadata or link-local address. Use `allowMetadata` and `SYNMON_BLOCK_METADATA=false` only if you really need it |
| `unwrap master key` at start-up | The identity lacks `kms:Decrypt` / `cloudkms.cryptoKeyDecrypter` / "Key Vault Crypto User", or the wrapped key belongs to another key or region |
| `database token` errors | RDS: IAM auth not enabled, or `rds_iam` not granted. Cloud SQL: IAM user missing, or instance flag `cloudsql.iam_authentication` off. Azure: principal not created with `pgaadauth_create_principal` |
