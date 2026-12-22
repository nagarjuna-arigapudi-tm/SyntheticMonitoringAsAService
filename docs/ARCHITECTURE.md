# synmon-aas — Architecture

Synthetic monitoring as a service: API checks and Playwright UI journeys run on a schedule from monitoring centers in different data centers. Results are labelled and pushed to Prometheus (remote write), an OpenTelemetry collector, or a local debug file.

## 1. Big picture

```mermaid
flowchart LR
  subgraph Primary["Orchestrator — primary site (OpenShift)"]
    UI[UI] --> API[api]
    UI --> SEC[secrets]
    UI --> COST[cost]
    SCH[scheduler ×2<br/>leader-elected] --> DB[(PostgreSQL<br/>persistence)]
    LIA[liaison a / b<br/>leader-elected] --> DB
    REP[reporter ×2<br/>leader-elected] --> DB
    API --> DB
    SEC --> DB
    COST --> DB
    LIA -- resolve --> SEC
    REP -- sink creds --> SEC
  end
  subgraph DR["Orchestrator — DR / COB site (standby)"]
    DR_ALL[same services<br/>SYNMON_SITE=dr] --> DRDB[(PostgreSQL replica)]
  end
  DB -. WAL streaming .-> DRDB
  SEC -. optional .-> VAULT[(HashiCorp Vault)]
  subgraph MC1["Monitoring center: mumbai (OpenShift)"]
    W1[worker] & W2[worker]
  end
  subgraph MC2["Monitoring center: pune (Podman on VM)"]
    W3[worker] & W4[worker]
  end
  W1 & W2 & W3 & W4 -- "mTLS + HMAC<br/>poll / heartbeat / result" --> LIA
  W1 & W2 & W3 & W4 -. failover .-> DR_ALL
  REP --> PROM[(Prometheus<br/>remote write)]
  REP --> OTEL[(OTel collector)]
  REP --> FILE[(debug file)]
```

There are two major components:

| Component | What it is | Instances |
|---|---|---|
| **Controller / orchestrator** | Source of truth for jobs and centers, scheduling, hand-off to workers, reporting, secrets, cost tracking | One **active** orchestrator at a time, with a DR/COB orchestrator on standby that takes over automatically |
| **Monitoring center** | A named group of worker containers in one data center or region (OpenShift/K8s Deployment, or Podman containers on a VM) | Many, one per location. The goal is geographic coverage, not resilience |

## 2. Orchestrator microservices

All orchestrator services are built from one Go binary (`synmon <service>`) and deployed as separate Deployments. They share state only through the persistence handler (PostgreSQL), never through memory, so any instance can crash and be replaced.

| Service | Responsibility | Scaling / HA |
|---|---|---|
| `api` | Management API for the UI and automation: jobs (create, validate, update, enable, delete), monitoring centers (create, rotate key), run history, observability overview | Stateless, N replicas |
| `scheduler` | Works out when every job runs at each of its centers, and hands runs to the liaison manager `SYNMON_HANDOFF_LEAD` (default **60 s**) before execution time | 2 replicas, **one leader** |
| `liaison` | Only endpoint the workers use. Delivers runs, keeps a **4 s** heartbeat per held run, reclaims runs from dead workers, and spreads load to the least-loaded worker | 2 single-replica Deployments per site, **one leader** across both sites |
| `reporter` | Labels the metrics from each run and pushes them to Prometheus remote write, OTLP or a debug file. Works from a durable outbox | 2 replicas, **one leader** |
| `secrets` | Secrets handler. Stores internal secrets encrypted with AES-256-GCM and resolves `vault:` references from HashiCorp Vault (KV v2, token or Kubernetes auth) | Stateless, N replicas |
| `cost` | Pricing catalog, resource tracking, accumulated and run-rate cost, cost metrics | Stateless |
| persistence handler | The `store.Store` interface (`internal/store`). PostgreSQL in production; an in-memory store with a JSON snapshot for development | PostgreSQL HA (CloudNativePG, sync replica in-site, WAL to DR) |

**Why the persistence handler is a library, not a separate HTTP service.** Every service reaches PostgreSQL through the same `Store` interface, which is the contract a separate service would expose. Putting another network hop in front of the database would add latency and a new failure point without adding resilience: the database is already the HA, replicated component. If a service boundary becomes necessary (for example, to swap the database), the interface is already in place.

## 3. Job lifecycle and timing

```mermaid
sequenceDiagram
  autonumber
  participant S as scheduler (leader)
  participant DB as persistence (runs table)
  participant L as liaison (leader)
  participant W as worker @ center
  participant R as reporter (leader)
  participant X as Prometheus / OTel
  loop every second
    S->>DB: INSERT run (job, center, t) ON CONFLICT DO NOTHING  — for every t ≤ now+60s
    S->>DB: save cursor next_run_at
  end
  loop every 2s
    L->>DB: pre-assign pending runs to least-loaded live worker
  end
  W->>L: POST /v1/worker/poll {capacity, running}  (every 20s)
  L->>DB: claim runs due before next poll (FOR UPDATE SKIP LOCKED), lease = 3×4s
  L-->>W: runs + lease tokens + job definitions
  Note over W: waits until scheduled time
  W->>L: POST secrets (lease token)  — only the lease holder gets values
  loop every 4s while holding runs
    W->>L: POST /v1/worker/heartbeat {runs}
    L->>DB: extend leases (fenced by token)
  end
  W->>L: POST result {metrics, assertions, output}
  L->>DB: complete run, report_status = pending (outbox)
  R->>DB: read pending reports
  R->>X: push labelled samples
  R->>DB: mark done (retry up to 10×)
```

All of these settings can be changed with environment variables (`internal/config`):

| Setting | Default | Env |
|---|---|---|
| Hand-off lead (scheduler → liaison) | 60 s | `SYNMON_HANDOFF_LEAD` |
| Worker poll interval (sent to workers in each poll answer) | 20 s | `SYNMON_WORKER_POLL_INTERVAL` |
| Heartbeat interval while a run is held | 4 s | `SYNMON_HEARTBEAT_INTERVAL` |
| Missed heartbeats before the worker is presumed dead | 3 | `SYNMON_HEARTBEAT_MISSES` |
| Leader lease TTL / renew | 15 s / 5 s | `SYNMON_LEASE_TTL`, `SYNMON_LEASE_RENEW` |
| Extra wait before DR takes over | 10 s (30 s in the OpenShift overlay) | `SYNMON_DR_TAKEOVER_DELAY` |
| Missed-run grace after an outage | 5 min | `SYNMON_MISSED_RUN_GRACE` |

**Load distribution.** The liaison manager pre-assigns each pending run to the live worker in that center with the lowest predicted load ((running + already pre-assigned) ÷ capacity), taking into account which job types the worker supports (`api`, `ui`). The pre-assignment is a preference: a run that is about to start (within 2 heartbeats) goes to whichever worker polls first, so a slow or dead preferred worker never delays it. Workers only ask for as many runs as they have free slots.

**Interval jitter.** Interval jobs get a stable offset within their period, based on a hash of the job and center. Jobs then don't all fire on the same second, which keeps worker and target load smooth.

## 4. Resilience

| Failure | What happens | Recovery time (defaults) |
|---|---|---|
| Worker crashes / container killed mid-run | Its heartbeats stop; the lease expires after 3 × 4 s; the run goes back to `pending` with `attempt+1` and another worker picks it up. If the dead worker comes back and reports late, the result is rejected because its lease token is stale | ≈ 12 s plus the next poll *(tested: requeued within 4 s of the expiry check, completed by the other worker)* |
| Run fails repeatedly on workers | After `maxAttempts` (default 2) the run is `abandoned` and reported as `synmon_check_success=0`, `status="abandoned"` | — |
| No worker picks a run up | After `SYNMON_STALE_RUN_AFTER` it is abandoned and reported, so gaps are visible | ≈ 70 s |
| Scheduler pod crash | The standby replica takes the lease. Hand-off is an idempotent insert and the cursor is saved after each hand-off, so nothing is duplicated or lost (unit-tested) | ≤ lease TTL (15 s). Runs are handed over 60 s early, so no run is missed |
| Liaison pod crash | The standby instance takes the lease. Workers get 503 from the standby until then, and move through their controller list | ≤ 15 s. Held runs keep their leases in the database |
| Reporter crash or sink outage | Results wait in the outbox (`report_status=pending`) and are pushed when the sink or the reporter is back (up to 10 attempts) | Automatic |
| Primary site lost | Promote the DR database replica. DR services take the leases `DRTakeoverDelay` after the primary leases expire, and workers fail over through `SYNMON_CONTROLLERS` | Database promotion + ≈ 25–45 s |
| Primary site returns | With `SYNMON_PREFER_PRIMARY=true` the DR leaders step down as soon as a healthy primary instance advertises itself (controlled failback); workers return to the primary on their next primary retry | Automatic |
| Database failover in-site | The CloudNativePG synchronous replica is promoted; services reconnect (`pgstore.Open` retries for 60 s) | ≈ 30 s |

**Guarantees.** A run executes *at least once* per scheduled time and center. Fencing with the lease token means only the current lease holder can report it. A partial sink failure is retried for all sinks, so a sink can receive the same sample twice with the same timestamp; Prometheus treats that as a duplicate sample.

**Split brain.** A leader steps down by itself when it cannot renew its lease for `TTL − renew` seconds, before another instance could have acquired it. Lease comparisons use the database clock, so clock skew between sites cannot extend a lease.

## 5. Data model (PostgreSQL)

`internal/store/pgstore/schema.sql`

- `jobs` (spec as JSONB, optimistic versioning, `org` and `bu` columns, names unique per ORG) and `job_centers`: the **primary source of truth** for jobs and the job ↔ monitoring center relation
- `centers` (encrypted shared key and its fingerprint), `workers` (last seen, capacity, running, kinds)
- `schedule_state`: the scheduler cursor per job and center
- `runs`: one row per (job, center, scheduled time), unique. `status='pending'` rows are the **hand-off queue**. The table also holds leases, results and the reporting outbox
- `leases`: leadership per role, including the `alive-primary:*` markers used for failback
- `secrets` (ciphertext only; tenant secrets keyed `t/<org>/<bu>/<name>`), `resources` (cost tracking), `app_config` (pricing, tenancy settings, ORGs with their BUs, and other persisted settings)

Instead of PostgreSQL, `SYNMON_STORE=dynamodb|firestore|cosmos` keeps the same entities in a managed key-value store (`internal/store/kvstore`). Atomic transitions are compare-and-swap writes, and small index items stand in for the partial indexes. See [CLOUD.md §2](CLOUD.md#2-persistence-on-public-cloud).

## 6. Security

- **Worker ↔ orchestrator:** mutual TLS (the client certificate's CN or SAN must match the center name) **and** an HMAC-SHA256 signature over method, path, timestamp, nonce and body hash, using the center's shared key. Requests outside ±5 minutes, or with a nonce already seen, are rejected as replays. Keys are issued once by the API, stored sealed with the master key, and can be rotated.
- **Secrets:** AES-256-GCM at rest, bound to the secret name (AAD). Values are released only to the worker holding the lease of a run that references them, are never written to disk by the worker, and are scrubbed from worker logs and results (verified: no secret values in metrics, logs or the state file). `${local:NAME}` keeps a secret inside its data center entirely, and Vault is supported for centrally managed secrets.
- **Management API and roles:** bearer admin token (App owner) or OIDC JWTs from your identity provider (RS256, issuer, audience checked). The UI signs users in with authorization code + PKCE. Roles: **App owner** (platform; changes anything, never reads tenant secret values), **client admin** (one ORG), **BU edit** and **BU view** (one business unit), from the ORG claim and SSO groups. Every endpoint checks the role; every change and every secret read is audit-logged. See [TENANCY.md](TENANCY.md). The service-to-service token protects `/internal/v1/resolve`.
- **Tenant isolation:** jobs and runs filtered by ORG and BU (other ORGs' jobs answer 404); secrets stored per BU, resolved only in the job's own ORG and BU, and sealed with a per-ORG key derived from the master key; external secret references (Vault, cloud secret managers) limited to App-owner-approved prefixes per ORG; tenant metric sinks limited to public https endpoints, re-checked at connect time.
- **Platform:** non-root, read-only root filesystem, all capabilities dropped, seccomp `RuntimeDefault`, default-deny NetworkPolicies, and a passthrough Route so mTLS terminates in the liaison pod.
- **Public cloud additions** ([CLOUD.md §3](CLOUD.md#3-security-on-public-cloud)): workload identity instead of cloud keys; master key wrapped by KMS / Cloud KMS / Key Vault; `aws-sm:` / `gcp-sm:` / `azure-kv:` secret references; OIDC sign-in for the management API with audit of every deploy; a built-in center CA for onboarding; L4 passthrough load balancers with source allow-lists; a worker egress guard plus NetworkPolicy that block cloud instance-metadata endpoints (SSRF); Pod Security "restricted" for center namespaces; least-privilege deployer RBAC in target clusters.

## 7. Cost tracking

The offering runs on VMs and OpenShift. Cost follows what was *requested*:

```
VM   hourly = price(instanceType)/h + Σ disk GB × price(disk class)/GB-month ÷ 730
OSE  hourly = replicas × (CPU cores × core-hour + memory GiB × GiB-hour) + Σ PVC GB × price(storage class) ÷ 730
```

- **Pricing catalog:** `config/pricing.json`. It can also be edited in the UI or with `PUT /v1/cost/pricing`, and the edited version is persisted.
- **Tracking:** every orchestrator pod registers itself from `SYNMON_SELF_RESOURCE`, which the manifests generate from the same table as the pod's resource requests. Each worker reports its container or VM spec in its poll. Anything not seen for 15 minutes is marked stopped. Resources that don't report themselves (database VMs, load balancers) can be registered through the UI or `POST /v1/cost/resources`.
- **Reporting:** `GET /v1/cost/summary` returns the accumulated cost for a time window (month-to-date by default), split by compute and storage, component, site or center, and platform, plus the monthly run-rate. Prometheus metrics: `synmon_cost_hourly`, `synmon_cost_month_to_date`, `synmon_cost_monthly_run_rate`.

Managed Kubernetes on public cloud adds the kinds `eks`, `gke`, `aks` and `k8s`, priced per requested vCPU and GiB from the `k8s` section of the catalog (same formula as OSE, per-provider rates).

## 8. Well-Architected pillars

| Pillar | How the design addresses it |
|---|---|
| **Operational excellence** | Everything is configuration: env vars, kustomize overlays per site, and jobs as JSON through the API or UI with server-side validation. Structured JSON logs, `/healthz`, `/readyz`, `/metrics` on every service and worker. Observability page with leaders, sites, workers, load and success rate. Runbooks in `docs/OPERATIONS.md`. One image for all orchestrator services |
| **Security** | mTLS plus HMAC with replay protection, encrypted secrets with lease-scoped release, Vault integration, data-center-local secrets, least-privilege containers, NetworkPolicies, no secrets in logs or results |
| **Reliability** | Leader election with DR takeover and controlled failback, crash-safe idempotent scheduling, heartbeat leases with fenced reassignment, durable reporting outbox, PodDisruptionBudgets, topology spread, retries with backoff, graceful shutdown that releases unstarted runs |
| **Performance efficiency** | Pull-based work distribution to the least-loaded worker; `FOR UPDATE SKIP LOCKED` claims; jittered schedules; batched heartbeats (one request per worker, not per run); one shared browser per worker with an isolated context per run; fresh connections for API checks so timings are real; partial indexes on hot queries |
| **Cost optimization** | Built-in cost model and tracking with per-component attribution and run-rate; small default requests; stateless services scale to demand; the dependency-free Go binary and distroless image keep the footprint small; run history retention (`SYNMON_RUN_RETENTION`) bounds storage |
| **Sustainability** | Work is spread over time rather than in bursts. No idle polling faster than needed (configurable intervals). Browsers are reused across runs. Old runs are pruned. Only metrics that are needed are collected (per-job `metrics` filter). Centers can be sized to their real job load, and the cost page shows where capacity is unused |

## 9. Design decisions and trade-offs

- **Workers pull work instead of the orchestrator pushing it.** Monitoring centers sit behind firewalls in other data centers, and outbound-only connections from centers are far easier to open. Pull also gives natural back-pressure and load balancing.
- **Go for the orchestrator, Node.js for workers.** Go fits the concurrency, timers and leader election, and its static binary means a small image. Workers use Node.js so API and UI checks share one runtime with Playwright, as the requirements suggested.
- **No dependencies except the PostgreSQL driver and Playwright.** Prometheus remote write (protobuf + snappy) and OTLP/HTTP JSON are implemented with the Go standard library, which means a smaller attack surface and simpler patching.
- **At-least-once delivery.** Exactly-once execution of external checks isn't achievable. Fencing prevents duplicate *results*.

## 10. Known limitations and next steps

- One OIDC issuer per installation; client organisations with their own identity providers federate into it. Several trusted issuers, and per-ORG KMS keys instead of keys derived from one master key, are next steps.
- The tenancy registry lives in `app_config` documents (one per ORG). Concurrent BU changes in the same ORG from two API replicas within milliseconds could lose one; retry if a BU is missing.
- The key-value stores scan run history for listings. Long retention windows belong on PostgreSQL.
- Failure screenshots are written inside the center when `SYNMON_ARTIFACTS_DIR` is set. Uploading them to object storage and linking them from the run would be a useful addition.
- The OTLP sink uses HTTP/JSON. gRPC isn't included, to stay dependency-free; most collectors accept both.
- Cost data is based on requested resources, not measured usage. Feeding in actual usage from OpenShift metering is a natural extension.
