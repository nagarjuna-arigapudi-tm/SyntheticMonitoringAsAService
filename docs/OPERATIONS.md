# Operations runbook

## 1. Install the orchestrator on OpenShift (both sites)

Prerequisites: the CloudNativePG operator (or any PostgreSQL 14+ with streaming replication to the DR site), and an internal CA for liaison and center certificates.

```bash
# Build and push images (once)
podman build -t $REG/synmon/orchestrator:0.3.0 orchestrator/
podman build -t $REG/synmon/monitoring-center:0.3.0 monitoring-center/
podman build -t $REG/synmon/ui:0.3.0 ui/

# Shared secrets. Generate once and use the SAME master key on both sites.
MASTER=$(openssl rand -base64 32); ADMIN=$(openssl rand -hex 24); INTERNAL=$(openssl rand -hex 24)

# Primary site
oc new-project synmon
oc apply -f deploy/openshift/database/postgres-primary.yaml
oc create secret generic synmon-orchestrator \
  --from-literal=SYNMON_DATABASE_URL="postgres://synmon:$(oc get secret synmon-db-app -o jsonpath='{.data.password}'|base64 -d)@synmon-db-rw:5432/synmon?sslmode=require" \
  --from-literal=SYNMON_MASTER_KEY="$MASTER" --from-literal=SYNMON_ADMIN_TOKEN="$ADMIN" --from-literal=SYNMON_INTERNAL_TOKEN="$INTERNAL"
oc create secret tls synmon-liaison-a-tls --cert=liaison-a.crt --key=liaison-a.key
oc create secret tls synmon-liaison-b-tls --cert=liaison-b.crt --key=liaison-b.key
oc create configmap synmon-client-ca --from-file=ca.crt=centers-ca.crt
oc apply -k deploy/openshift/overlays/primary

# DR site (same commands, but the replica database and the dr overlay)
oc apply -f deploy/openshift/database/postgres-dr.yaml
oc apply -k deploy/openshift/overlays/dr
```

The liaison certificates must include the route hostnames in their SANs. For a development PKI, run `deploy/certs/gen-dev-certs.sh`.

With `SYNMON_SITE=dr`, the DR services run but stay on standby: they never take a lease while the primary is healthy.

## 1b. Install on EKS, GKE or AKS

See [CLOUD.md §1](CLOUD.md#1-run-the-orchestrator-on-eks-gke-or-aks): run `deploy/cloud/<cloud>/setup.sh orchestrator`, push the images, fill in `deploy/kubernetes/overlays/<cloud>`, then `kubectl apply -k`. For DR, use a second region with `SYNMON_SITE=dr` and a cross-region store.

## 2. Add a monitoring center

**On a public cloud Kubernetes cluster:** use one-step onboarding (UI **Cloud**, `deploy/cloud/onboard-center.sh` or `POST /v1/onboard`). It registers the center, issues the key and client certificate, deploys and reports the rollout; see [CLOUD.md §5](CLOUD.md#5-onboarding-a-monitoring-center-on-public-cloud). The manual steps below are for OpenShift and VMs.

1. In the UI, open **Monitoring centers**, choose **Add center** and copy the shared key. It is shown only once.
2. Issue a client certificate with `CN=<center name>` from the centers CA.
3. Deploy the workers:
   - **OpenShift / Kubernetes:** edit `deploy/openshift/monitoring-center/worker.yaml` (center name, controller URLs), create the `synmon-center` secret as described in that file's header, then run `oc apply -f`.
   - **Podman on a VM:** copy `deploy/podman/center.env.example` to `/etc/synmon/center.env` and put the certificates in `/etc/synmon/certs/`. Then either run `run-center.sh 2` or install the Quadlet unit `synmon-worker@.container`.
4. The center's workers appear on the **Observability** page within one poll interval.

`SYNMON_CONTROLLERS` must list **every** liaison instance of **both** sites, primary first. Workers move through the list when an instance is unreachable or answers 503 (standby), and try the primary again every `SYNMON_PRIMARY_RETRY_MS` (60 s).

## 3. Site failover (DR / COB)

**Unplanned (primary site lost):**

1. Promote the DR database: `kubectl cnpg promote synmon-db -n synmon` (or set `spec.replica.enabled: false`).
2. Nothing else is needed. The DR scheduler, liaison and reporter take their leases `SYNMON_DR_TAKEOVER_DELAY` after the primary leases expire, and workers fail over to the DR liaison routes.
3. Check: the Observability page shows **Active orchestrator site: dr** and lease epochs have increased. The metric `synmon_leader{site="dr"} == 1` for every role.

Runs due during the gap are handed over late. Anything older than `SYNMON_MISSED_RUN_GRACE` (5 min) is skipped and counted in `synmon_scheduler_missed_runs_total`.

**Planned switchover:** scale the primary site's orchestrator Deployments to 0, promote the DR database, and wait for the DR leases (about 30 s).

**Failback:**

1. Rebuild the primary database as a replica of the DR cluster and let it catch up.
2. Switch the database roles back (demote DR, promote primary).
3. Start the primary orchestrator services. With `SYNMON_PREFER_PRIMARY=true`, the DR leaders step down as soon as a primary instance renews its `alive-primary` lease.

## 4. Routine tasks

**Release upgrades and rollbacks:** follow [VERSIONING.md](VERSIONING.md). Upgrade one component at a time (secrets → api/cost → scheduler/reporter/liaison → UI → DR site → centers → configs). Roll back in the reverse order. Check UI **Releases** / `GET /v1/versions` before and after.

| Task | How |
|---|---|
| Onboard a client ORG | Tenants → Add an ORG (name, display name, the value of the ORG claim), create its client admin group in the identity provider; the client admin then adds business units. See [TENANCY.md](TENANCY.md#onboarding-a-tenant) |
| Change SSO group names | Tenants → How sign-in maps to roles (applies to the next request); or `SYNMON_TENANT_*` defaults before the first save |
| Offboard a client ORG | Disable it (users lose access, jobs keep running), delete its jobs and secrets, then delete the ORG |
| Who did what | `audit:` log lines carry the caller for every change and every secret read |
| Rotate a center's shared key | UI → Monitoring centers → Rotate key, then update the center's `SYNMON_SHARED_KEY` secret and restart its workers. The old key stops working right away (cached for up to 60 s) |
| Rotate a cloud center's key and certificate | UI → Cloud → Rotate, or `POST /v1/deploy/rotate {"center": "..."}`: new key and client certificate, redeployed to the same cluster, rolling restart |
| Center certificates about to expire | Cloud → Deployments shows the expiry (90 days by default, `SYNMON_CENTER_CERT_TTL`). Rotate before it passes |
| Rotate the KMS key that wraps the master key | Enable automatic rotation in KMS / Cloud KMS / Key Vault (the setup scripts do). Old versions keep unwrapping. To move to another key or cloud, keep the master key and re-wrap it: `SYNMON_MASTER_KEY_KMS=<old> SYNMON_MASTER_KEY_WRAPPED=<old wrapped> synmon rewrap --to <new key>`, then roll out the two printed values |
| Rotate the center CA | `synmon ca-init`, put the new certificate *and* the old one into the liaison's `synmon-center-ca` trust (concatenate PEMs), switch the api service to the new key, rotate every center, then drop the old certificate |
| Rotate liaison or center certificates | Replace the TLS secrets or files and restart. The centers CA is in `synmon-client-ca` |
| Change timing (poll, heartbeat, hand-off) | Edit `synmon-config` and restart the services. Workers pick up the new poll and heartbeat intervals from the next poll answer |
| Update prices | UI → Cost → Price catalog, or `PUT /v1/cost/pricing` |
| Scale a center | Change the worker replica count or `SYNMON_CAPACITY`. Load distribution adapts automatically |
| Retention | `SYNMON_RUN_RETENTION` (default 7 days) for run history |
| Backups | CloudNativePG continuous backup (WAL archive) covers jobs, secrets (ciphertext), schedule and history. Keep `SYNMON_MASTER_KEY` in your vault: without it, stored secrets cannot be decrypted. On public cloud: managed database snapshots / PITR, DynamoDB point-in-time recovery, Firestore PITR, Cosmos DB continuous backup, plus the KMS key that wraps the master key (never schedule its deletion) |

## 5. Alerts to configure (PromQL)

```promql
# No active leader for a role (orchestrator down on both sites)
max by (role) (synmon_leader) == 0
# Running on DR
max(synmon_leader{site="dr"}) == 1
# Center has no live workers (scrape the workers or use the observability API)
sum by (center) (synmon_worker_runs_held >= 0) == 0
# Checks failing (per job/center)
avg_over_time(synmon_check_success[10m]) < 0.8
# Runs abandoned (no worker capacity or workers crashing)
increase(synmon_liaison_runs_abandoned_total[15m]) > 0
# Reporting stuck
synmon_reporter_backlog > 100
# Certificates of monitored endpoints
synmon_tls_cert_expiry_days < 14
# Spend
synmon_cost_monthly_run_rate > 500
```

## 6. Troubleshooting

| Symptom | Check |
|---|---|
| Worker logs `poll failed: no controller reachable` | Routes and DNS from the center; the CA in `SYNMON_CA`; whether at least one liaison is active (Observability → leases) |
| `401 client certificate does not match center` | The certificate's CN/SAN must equal `SYNMON_CENTER` |
| `401 bad signature` | Wrong or rotated `SYNMON_SHARED_KEY` |
| `401 timestamp outside allowed skew` | The worker host's clock (NTP) |
| Runs `abandoned: not picked up in time` | No live worker in that center, or no free capacity; or the center doesn't support the job type (`SYNMON_KINDS`) |
| Runs requeued repeatedly | Workers are dying (OOM: raise the memory limit for UI journeys) or heartbeats can't get through |
| Reports stay pending | Sink URL or credentials; see `report_error` on the run (`GET /v1/runs/{id}`) and the reporter logs |
| `decrypt ... wrong SYNMON_MASTER_KEY?` | The DR site was started with a different master key |
