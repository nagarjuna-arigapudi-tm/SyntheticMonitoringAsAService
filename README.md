# synmon-aas — Synthetic Monitoring as a Service

Runs API checks and Playwright UI journeys on a schedule from monitoring centers in different data centers, then labels the results and pushes them to Prometheus remote write, an OpenTelemetry collector, or a local debug file. The orchestrator is built from microservices with leader election, a DR (COB) site with automatic failover, crash-safe scheduling, heartbeat-based work leases, built-in secrets handling with Vault support, and cost tracking for VM, OpenShift and EKS / GKE / AKS resources. Release 0.2 adds deploying and onboarding monitoring centers to Kubernetes on AWS, GCP and Azure, cloud-native security and persistence, and n-1 release compatibility. Release 0.3 adds tenants: client ORGs with business units, SSO roles (App owner, client admin, BU edit, BU view), per-ORG secret isolation and public reports.

- **Design:** [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), covering components, timing, resilience, security, cost model and the six Well-Architected pillars
- **Job configuration:** [docs/JOB_CONFIG.md](docs/JOB_CONFIG.md)
- **Operations and DR runbook:** [docs/OPERATIONS.md](docs/OPERATIONS.md)
- **Releases and upgrades:** [docs/VERSIONING.md](docs/VERSIONING.md). Configs carry a `configVersion`; every component accepts the current release and n-1, for one-at-a-time upgrades and rollback
- **Tenants and roles:** [docs/TENANCY.md](docs/TENANCY.md), covering ORGs and business units, how SSO groups map to the App owner, client admin, BU edit and BU view roles, isolation, and public reports
- **Public cloud (AWS / GCP / Azure):** [docs/CLOUD.md](docs/CLOUD.md), covering the orchestrator on EKS / GKE / AKS, deploying and onboarding monitoring centers to cloud Kubernetes, cloud security, and managed PostgreSQL / DynamoDB / Firestore / Cosmos DB persistence
- **Technical and functional specification (release 0.2):** [Word](docs/synmon-aas-technical-functional-spec.docx) or [PDF](docs/synmon-aas-technical-functional-spec.pdf), the complete design in one document

```
orchestrator/        Go: api, scheduler, liaison, reporter, secrets, cost  (one binary: synmon <service>)
monitoring-center/   Node.js worker: communication handler, secrets handler, API runner, Playwright UI runner
ui/                  React + Vite: SSO sign-in, role-aware jobs and reports, secrets, tenants, business units, centers, cost
deploy/compose/      everything on one host with podman-compose / docker compose
deploy/openshift/    kustomize base + primary/dr overlays, CloudNativePG examples, monitoring-center Deployment
deploy/kubernetes/   EKS / GKE / AKS overlays on the same base, target-cluster RBAC, cloud CNPG examples
deploy/cloud/        per-cloud setup scripts (identities, KMS, registry, store), onboard-center.sh, push-images.sh
deploy/podman/       monitoring center on a VM (script + Quadlet unit)
deploy/certs/        development PKI for mTLS
examples/jobs/       API and UI journey job definitions
config/pricing.json  price catalog for cost tracking
```

## Quick start on your Mac (no containers)

You need Go 1.24 or newer and Node 20 or newer.

```bash
# 1. Orchestrator: all services in one process with an in-memory store
cd orchestrator
go mod tidy                      # downloads the PostgreSQL driver (pgx)
go build -o synmon ./cmd/synmon
export SYNMON_MASTER_KEY=$(./synmon keygen) SYNMON_ADMIN_TOKEN=admin SYNMON_SNAPSHOT_PATH=./dev-state.json
./synmon all                     # listens on :8080

# 2. UI (second terminal)
cd ui && npm install && npm run dev       # http://localhost:5173 — paste "admin" as the token

# 3. Register a center and start a worker (third terminal)
KEY=$(curl -s -XPOST localhost:8080/v1/centers -H 'Authorization: Bearer admin' \
      -d '{"name":"local","region":"laptop"}' | sed -n 's/.*"sharedKey":"\([^"]*\)".*/\1/p')
cd monitoring-center && npm install && npx playwright install chromium
SYNMON_CENTER=local SYNMON_PRIMARY_URL=http://localhost:8080 SYNMON_SHARED_KEY=$KEY npm start
```

Then create a job in the UI (Jobs → New job) or post one of the files in `examples/jobs` after changing its `centers` to `["local"]`. To see metrics without a Prometheus server, add a `{"type":"file","path":"debug.jsonl"}` sink; output goes to `./metrics-debug/debug.jsonl`.

To use PostgreSQL instead of the in-memory store, set `SYNMON_DATABASE_URL=postgres://user:pw@localhost:5432/synmon?sslmode=disable`. The schema is created automatically.

## Public cloud in short

```bash
# orchestrator on EKS (GKE / AKS: overlays/gcp, overlays/azure)
REGION=eu-west-1 CLUSTER=synmon-prod deploy/cloud/aws/setup.sh orchestrator
kubectl apply -k deploy/kubernetes/overlays/aws

# a cluster that will run monitoring centers, then a center on it in one step
REGION=eu-west-1 TARGET_CLUSTER=centers-eu deploy/cloud/aws/setup.sh target
curl -XPUT $API/v1/deploy/targets/centers-eu -H "Authorization: Bearer $T" \
  -d '{"provider":"aws","cluster":"centers-eu","region":"eu-west-1","credentials":{"source":"workload"}}'
SYNMON_API=$API SYNMON_TOKEN=$T deploy/cloud/onboard-center.sh frankfurt centers-eu
```

Or in the UI: **Cloud → Add a cluster → Onboard a monitoring center**. See [docs/CLOUD.md](docs/CLOUD.md).

## Containers

```bash
cd deploy/compose
cp .env.example .env             # fill in the values
podman-compose up -d --build     # or: docker compose up -d --build
./bootstrap-center.sh local      # registers a center, generates certs, starts 2 workers
open http://localhost:8088
```

For OpenShift and VM deployments of monitoring centers, see [docs/OPERATIONS.md](docs/OPERATIONS.md).

## Tests

```bash
cd orchestrator && go test ./...           # scheduling, hand-off, heartbeat/requeue, fencing, failover to DR and back,
                                           # replay protection, cron, remote-write encoding, cost math, example jobs
                                           # + the same flows on the key-value store, DynamoDB/Firestore/Cosmos conformance,
                                           #   AWS SigV4 test vector, GCP/Azure tokens, OIDC, center CA, cloud deployer
                                           # + tenants: role matrix, cross-ORG isolation, secret scoping, public reports, upgrade guard
cd monitoring-center && npm test           # JSONPath, assertions, secrets redaction, API runner (timings, TLS, timeouts), metadata egress guard
```

## API at a glance

| Path | Service | Purpose |
|---|---|---|
| `GET/POST /v1/jobs`, `GET/PUT/DELETE /v1/jobs/{id}`, `POST /v1/jobs/validate`, `GET /v1/jobs/{id}/runs`, `PUT /v1/jobs/{id}/public` | api | Jobs, filtered by ORG and BU; publishing reports |
| `GET /v1/me`, `GET/POST /v1/orgs`, `PUT/DELETE /v1/orgs/{org}`, `POST /v1/orgs/{org}/bus`, `DELETE /v1/orgs/{org}/bus/{bu}`, `GET/PUT /v1/tenancy/settings` | api | Who am I, tenants, business units, SSO group settings |
| `GET /public/v1/reports/{id}`, `GET /public/v1/auth-config` | api | Published reports and UI sign-in settings (no authentication) |
| `GET/POST /v1/centers`, `POST /v1/centers/{name}/rotate-key`, `DELETE /v1/centers/{name}` | api | Monitoring centers |
| `GET /v1/runs`, `GET /v1/runs/{id}`, `GET /v1/workers`, `GET /v1/observability/overview` | api | History and observability |
| `GET /v1/secrets`, `PUT/DELETE /v1/secrets/{org}/{bu}/{name}`, `GET /v1/secrets/{org}/{bu}/{name}/value` | secrets | Secrets per business unit; values readable by BU viewers and client admins only, never by the App owner |
| `GET /v1/cost/summary`, `GET/POST /v1/cost/resources`, `GET/PUT /v1/cost/pricing`, `POST /v1/cost/estimate` | cost | Cost tracking |
| `GET/PUT/DELETE /v1/deploy/targets/{name}`, `POST /v1/deploy/{package,apply,rotate,undeploy}`, `GET /v1/deploy/deployments`, `POST /v1/onboard` | api | Cloud deploy targets, center packages, one-step onboarding |
| `POST /v1/worker/{poll,heartbeat}`, `POST /v1/worker/runs/{id}/{secrets,result}` | liaison | Worker protocol (mTLS + HMAC) |
| `GET /v1/versions` | api | Release, config / protocol / schema versions, and every component's place in the current / n-1 window |
| `/healthz`, `/readyz`, `/metrics` | all | Probes and Prometheus metrics |

All management endpoints require `Authorization: Bearer $SYNMON_ADMIN_TOKEN` (App owner), or an OIDC token from your identity provider when `SYNMON_OIDC_ISSUER` is set; what the caller may do follows from its role ([TENANCY.md](docs/TENANCY.md)). Centers, cloud deploy, cost, observability, releases and tenants need the App owner role.
