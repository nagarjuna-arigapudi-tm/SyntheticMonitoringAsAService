# Tenants, business units and roles

Release 0.3 lets many client organisations (**ORGs**) share one synmon installation. Each ORG
splits its work into **business units (BUs)**. Users sign in with SSO; the ORG comes from a
claim in their token and the role from their group membership. Every API call is checked on
the server; the UI only hides what a role cannot do.

## Roles

| | App owner | Client admin | BU edit | BU view |
|---|---|---|---|---|
| Who | runs the platform | one ORG | one BU of one ORG | one BU of one ORG |
| How (default) | group `synthetic_monitoring_app_owner`, or the admin token | group `synthetic_monitoring_client_admin` + ORG claim | group `synthetic_monitoring_<bu>_edit` + ORG claim | group `synthetic_monitoring_<bu>_view` + ORG claim |
| Jobs: create, change, delete | every ORG | own ORG | own BU | — |
| Job configuration and reports | every ORG | own ORG | own BU | own BU |
| Secrets: set, replace, delete | every ORG | own ORG | own BU | — |
| Secrets: **read values** | **never** | own ORG | — | own BU |
| Register / remove BUs | every ORG | own ORG | — | — |
| Mark a report public | every ORG | own ORG | — | — |
| ORGs, group settings, monitoring centers, cloud deploy, cost, releases, observability | yes | — | — | — |

A user may hold several roles (for example `payments` edit and `search` view). A user in no
group of their ORG, or whose ORG is not registered, can sign in but gets no access; the UI
says why.

The App owner can change anything a tenant can, but there is no way for the App owner to read
a tenant's secret value: the value endpoint refuses that role (also when the same person holds
a tenant role), the list never contains values, and run results are redacted by the workers.
Values are visible only to the ORG's client admins and the BU's viewers, and every read is
logged (`audit: secret value read`).

## How sign-in maps to roles

1. The UI signs users in with the platform's OpenID Connect provider (authorization code with
   PKCE, ID token kept in the browser session only). Configure `SYNMON_OIDC_ISSUER`,
   `SYNMON_OIDC_AUDIENCE` (the UI's client id) and, if different, `SYNMON_OIDC_CLIENT_ID`;
   allow `https://<ui host>/` as redirect URI. Set `OIDC_CONNECT_SRC` on the UI container to
   the provider's origin (its token endpoint is called from the browser).
2. `SYNMON_OIDC_GROUP_CLAIM` (default `groups`) names the claim with the user's groups or roles.
3. **App owner**: membership of `SYNMON_OIDC_ADMIN_GROUP` (default
   `synthetic_monitoring_app_owner`; environment only, so nobody can lock the App owner out
   from the UI), or the static admin token.
4. **ORG**: the value of the ORG claim (default `org`) is looked up among the registered ORGs'
   *claim values*.
5. **Client admin / BU roles**: group names from the App owner's settings, with `{bu}` and
   optionally `{org}` placeholders. Only BUs registered in the user's ORG count.

The App owner edits the claim and group names under **Tenants** (`PUT /v1/tenancy/settings`);
`SYNMON_TENANT_ORG_CLAIM`, `SYNMON_TENANT_CLIENT_ADMIN_GROUP`, `SYNMON_TENANT_BU_EDIT_GROUP`
and `SYNMON_TENANT_BU_VIEW_GROUP` preset them until settings are saved. When several ORGs share
one identity provider and its group namespace, use `{org}` (for example
`sm_{org}_{bu}_edit`) so one ORG's group cannot grant access in another.

Provider notes:

- **Okta, Keycloak, Auth0, Ping**: add the ORG as a custom claim (a user attribute) and the
  groups claim to the ID token.
- **Microsoft Entra ID**: groups arrive as object ids by default. Prefer **app roles** on the
  app registration with the role names above as values and `SYNMON_OIDC_GROUP_CLAIM=roles`;
  map the ORG with an optional claim or directory extension. Guests from client tenants work
  through B2B, or federate each client tenant.
- **Amazon Cognito**: groups are in `cognito:groups`; the ORG is a custom attribute such as
  `custom:org` (`SYNMON_TENANT_ORG_CLAIM=custom:org`).
- **Google sign-in** carries neither groups nor an ORG. Use Identity Platform with custom
  claims, or another provider, for tenant users.

There is one trusted issuer per installation. Client organisations with their own identity
providers are connected by federating them into it (the usual SSO broker setup).

## Onboarding a tenant

1. **App owner**: Tenants, then *Add an ORG*: name (`acme`), display name, and the value the
   provider sends in the ORG claim (`Acme`). Optionally a client admin group for this ORG only,
   allowed external secret prefixes and sink URL prefixes (below).
2. In the identity provider: create the client admin group and put the client's admins in it.
3. **Client admin**: Business units, then add `payments`, `search`, ... The page shows the edit
   and view group names to create in the provider.
4. Users in those groups sign in and work in their BU. A new BU takes one form and two groups;
   nothing is redeployed.

API: `POST /v1/orgs`, `PUT /v1/orgs/{org}`, `POST /v1/orgs/{org}/bus`,
`DELETE /v1/orgs/{org}/bus/{bu}`, `GET /v1/orgs`, `GET /v1/me`. A BU or ORG that still holds
jobs or secrets cannot be removed. Disabling an ORG removes its users' access; its jobs keep
running.

## Isolation

| Concern | How tenants are kept apart |
|---|---|
| Data | Every job has `org` and `bu`. Listing, reading, changing and deleting jobs and runs is filtered by role; jobs of other ORGs answer 404, so their existence does not leak. Job names are unique per ORG (`org/name` is unique across the installation). |
| Secrets | Stored per BU (`t/<org>/<bu>/<name>`). A job resolves `${secret:NAME}` only in its own ORG and BU, on the liaison and in the reporter. Each ORG's values are sealed with its own data key (HKDF from the master key) and the store key as additional data, so a ciphertext copied into another ORG or BU does not decrypt. |
| External secrets | The orchestrator reads Vault and cloud secret managers with its own identity, so a tenant could otherwise name another tenant's path. Jobs may use `vault:`, `aws-sm:`, `gcp-sm:`, `azure-kv:` (and the centers' `local:` / `env:`) references only under the prefixes the App owner allows for the ORG (`secretRefPrefixes`, e.g. `vault:secret/data/acme/`); checked when the job is saved and again at every resolution. |
| Center secrets | `${local:NAME}` and `${env:NAME}` are resolved by the monitoring center from its own local secrets file and environment (which holds the center's key). Centers are shared, so tenant jobs may not use them unless the App owner allows a prefix (for example `local:acme-`) in `secretRefPrefixes`. |
| Metric sinks | By default a tenant may push only to public `https` endpoints: no file sinks, no private, loopback, link-local or cluster-internal destinations. The reporter re-checks the resolved address when it connects, with no proxy and no redirects. The App owner can open specific prefixes (`sinkUrlPrefixes`) or everything (`*`). |
| Platform | Monitoring centers are shared infrastructure owned by the App owner. Tenants see center names and regions (to pick where jobs run), never keys, workers, cost or other tenants. |
| Audit | Every change (jobs, secrets, BUs, ORGs, settings, publication) and every secret read is logged with the caller (`audit:` lines). |

## Public reports

A client admin (or the App owner) can make a job's report public: **Jobs, then the job, then
Make public**, or `PUT /v1/jobs/{id}/public {"public": true}`. The report gets an unguessable
link (`/#/public/<128-bit id>`) that works without signing in. It shows the job name,
description, centers, success rate and run outcomes with timings for the last 24 hours, and
never job configuration, URLs, labels, error texts, outputs or secrets. Making it private
breaks the link; publishing again creates a new one. BU editors cannot publish or withdraw a
report, and their job edits keep its setting.

## The default ORG and upgrades from 0.2

Everything created before 0.3 belongs to the ORG `default` and its BU `default`. Pre-0.3
secret names keep working there. The default ORG starts with no claim value (nobody signs in to
it as a tenant) and with unrestricted external references and sinks, as before. App owner tools
keep using it.

An orchestrator service of release 0.2 resolves secrets without the job's ORG. While any 0.2
orchestrator service is still running (seen in the last 10 minutes), the API refuses jobs
outside the default ORG with 409 and names the old services. Finish the upgrade (Releases
page), then onboard tenants. Rolling back to 0.2 after tenants exist hides their jobs' scope
from the 0.2 services, so roll back only before onboarding, or restore the backup taken before
the upgrade.

Breaking change: with OIDC enabled and `SYNMON_OIDC_ADMIN_GROUP` empty, 0.2 made every
signed-in user an administrator. 0.3 uses `synthetic_monitoring_app_owner` as the default App
owner group, and other users get only their tenant roles.
