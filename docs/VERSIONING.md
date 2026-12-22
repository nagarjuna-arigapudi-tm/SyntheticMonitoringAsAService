# Releases, versioned configuration and n-1 compatibility

Every server component accepts the **current release and the previous one ("n-1")**:

- **Rolling upgrades:** components (and sites) can be upgraded one at a time, with no big-bang upgrade of the whole offering.
- **Rollback:** any component can go back to the previous stable release without touching the others.
- **DR across releases:** the DR (COB) site may run one release behind the primary.

This release is **0.2.0**. It works with **0.1.x** components, which predate versioning and are treated as n-1.

## What is versioned

Three integers move independently of the release number. Each one increases by **at most one per release**.

| Version | Where it appears | Current (0.3) | Accepted |
|---|---|---|---|
| **Config version** | `configVersion` in documents: job definitions, `config/pricing.json`, deploy targets. `SYNMON_CONFIG_VERSION` in every service and worker environment (ConfigMaps, `.env`, `center.env`, center packages) | 2 | 1, 2 (missing = 1) |
| **Protocol version** | worker ↔ liaison wire protocol, `protocolVersion` in every poll and poll answer | 2 | 1, 2 (missing = 1) |
| **Schema version** | persisted data layout, recorded in the store as `release.schema` | 3 | store at 2, 3 or 4 |
| **Release** | semantic version of images and binaries, the `app.kubernetes.io/version` label, `synmon version`, `GET /v1/versions` | 0.3.0 | 0.2.x – 0.3.x |

"n-1" always means the previous **minor** release (0.2 for 0.3, and 0.9 for 1.0 if 0.9 was the last 0.x). A jump of two releases, or across a major version, is not supported in one step: upgrade through the intermediate release.

`synmon version` prints the identity and window of a build:

```json
{"release":"0.3.0","configVersion":2,"minConfigVersion":1,"protocolVersion":2,"minProtocolVersion":1,
 "schemaVersion":3,"minSchemaVersion":2,"supportsReleases":"0.2.x - 0.3.x"}
```

## How each component honours the window

### Configuration documents

Every reader of a document checks its `configVersion`:

- **Newer than it understands** (n+1): refused with a clear message, so a rolled-back component never misreads a newer config.
- **Current or n-1:** accepted. An n-1 document is **upgraded on read** and stored in the current format.
- **Older than n-1:** refused, with the advice to convert it with the previous release.

Converters in this release:

| Document | n-1 → n conversion |
|---|---|
| job | `model.upgradeJob`: no meaning changed in 0.2, only the version is stamped |
| price catalog | `cost.UpgradePricing`: version-1 catalogs get the new `k8s` (EKS/GKE/AKS) rates filled in |
| deploy target | stamped (new document type in 0.2) |

### Service and worker environments

`SYNMON_CONFIG_VERSION` is checked at start-up:

- **n+1:** the process exits with a clear error.
- **n-1, or missing:** the process starts and logs a warning to update the configuration.

### Worker protocol

Workers send `protocolVersion` on every poll. The liaison:

- **serves n and n-1 workers**, using the lower of the two protocols (`protocolVersion` in the answer), and sets `upgradeAdvised` for n-1 workers;
- **refuses older workers with `426 Upgrade Required`**, saying which protocol is the oldest accepted. The metric `synmon_liaison_rejected_protocol_total` counts these refusals.

A worker that is newer than its orchestrator (for example, after an orchestrator rollback) sees the lower protocol in the answer, logs "compatibility mode" once, and keeps working. Protocol 2 only adds optional fields, so 0.1 workers and 0.1 orchestrators simply ignore them.

### Stored data

At start-up every orchestrator service runs the schema gate (`internal/upgrade`):

| Store schema vs. build | What happens |
|---|---|
| equal | run |
| one older | run the one-step migration (expand-only, idempotent), record the new schema |
| one newer | run as the n-1 release (rolling upgrade in progress, or a rollback). The recorded schema is **never lowered** |
| further apart | refuse to start, with the reason |

A store created before versioning that already holds data counts as schema 1, which release 0.3 refuses: go through 0.2 first.

**Schema 2 → 3 (release 0.3, tenants):** jobs gain `org` and `bu` (PostgreSQL adds the columns and replaces the global unique name with one per ORG; documents without them belong to the default ORG), and tenant secrets are stored under `t/<org>/<bu>/<name>`. Existing data stays where it is, so 0.2 services keep working. Config and protocol versions do not change in 0.3. While any 0.2 orchestrator service is running, the API refuses jobs outside the default ORG (a 0.2 liaison or reporter would resolve their secrets without the ORG): finish the upgrade before onboarding tenants. See [TENANCY.md](TENANCY.md#the-default-org-and-upgrades-from-02).

### Other interfaces

- **Internal and management APIs:** versioned in the path (`/internal/v1`, `/v1`). Within the window they only gain optional fields and new endpoints.
- **Deployment packages:** the deployer writes `SYNMON_CONFIG_VERSION` and the `app.kubernetes.io/version` label (the worker image tag) into every package. Each center can therefore stay on its release until it is upgraded.

## Rules for every release (contributors)

1. **Expand, then contract.** A release may only **add** optional fields to configs, wire messages and stored data, and new endpoints or tables. It must still read the n-1 form, converting on read where needed. Renaming or removing something happens **one release later**, once `GET /v1/versions` shows no n-1 component left.
2. **One step per release.** Bump `version.Config`, `version.Protocol` or `version.Schema` by at most one, and add the converter or migration for that step (`upgradeJob`, `UpgradePricing`, `upgrade.Migrations[n]`, worker `noteVersions` for protocol behaviour).
3. **Migrations are additive and idempotent.** Several services can start at once, and the n-1 release must keep running against the migrated data.
4. **Default to n-1 behaviour.** A feature that needs every component on n (for example, a new required wire field) is enabled only once the fleet is on n. Check `upgradeComplete` in `GET /v1/versions` before turning it on.
5. **Test both directions.** Keep tests that feed n-1 documents and protocol to the n build (`TestReleaseCompatibilityWindow`, `internal/version`). The flow tests run the previous release's wire format through the liaison.

## Upgrading (n-1 → n)

Check first: `GET /v1/versions` (UI **Releases**) must show every component as `current` or `n-1`. Anything `unsupported` has to be brought into the window first.

Recommended order. Each step can be paused or rolled back on its own.

1. **Back up** the store (snapshot / PITR) and, on cloud, check that the KMS key is healthy.
2. **One orchestrator service at a time**, on the primary site:
   - `secrets` first;
   - then `api` and `cost`. The first service on n migrates the store schema;
   - then `scheduler`, `reporter`, `liaison-a`, `liaison-b`. The leader-elected services move leadership as pods restart. The liaisons keep serving n-1 workers.
3. **UI.**
4. **DR site:** same order. It may stay on n-1 for as long as you like within the window.
5. **Monitoring centers** at their own pace. On OpenShift or VMs, change the image tag; on cloud clusters, use `POST /v1/deploy/apply` (or **Cloud → Deployments**) with `options.image` set to the new tag. Workers roll one at a time, and runs in flight are requeued if needed.
6. **Configuration last.** Once a component is on n, raise its `SYNMON_CONFIG_VERSION` to n and save documents in the n format. Until then, n-1 configs keep working.

The upgrade is complete when `upgradeComplete` is true. Only then start the *next* release's contract steps.

## Rolling back (n → n-1)

Roll back **in the reverse order of the upgrade**, one component at a time, by restoring the previous image tag:

```bash
kubectl -n synmon set image deployment/synmon-liaison-a synmon=<registry>/orchestrator:0.1.4
# or: revert the image tag in the overlay and kubectl apply -k
```

What still works during and after a rollback:

- The **store** is readable by n-1, because schema changes are expand-only and the recorded schema is never lowered.
- **Workers on n** fall back to the n-1 protocol automatically.
- **n-1 components accept n-format documents only if they understand them.** Leave `SYNMON_CONFIG_VERSION` and documents at n-1 until the upgrade is finished, which step 6 above already does. A rolled-back component refuses an n+1 config loudly instead of misreading it.

**Rolling back further than one release** is not supported, because the data could be two schema steps ahead. Restore the backup from step 1 instead.

## Mixed-version checklist

| Situation | Supported |
|---|---|
| liaison n, workers n-1 | yes (upgrade advised) |
| liaison n-1, workers n | yes (compatibility mode) |
| scheduler n, liaison n-1 (same store) | yes (expand-only schema) |
| primary site n, DR site n-1 | yes |
| any component at n-2, or n+2 | no: `426` for workers, start-up refusal for services, `unsupported` in `/v1/versions` |
