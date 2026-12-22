# Job configuration reference

Jobs are JSON documents. The UI's job form produces the same JSON as the API (tick **Edit as JSON** to see it).

```
POST   /v1/jobs            create
POST   /v1/jobs/validate   validate only (returns the secrets the job uses)
GET    /v1/jobs/{id|name|org%2Fname}
PUT    /v1/jobs/{id|name}  replace (send "version" to guard against concurrent edits)
DELETE /v1/jobs/{id|name}
GET    /v1/jobs/{id}/runs?center=&status=&limit=
PUT    /v1/jobs/{id}/public   {"public": true|false}: client admin or App owner
```

Full examples are in [`examples/jobs`](../examples/jobs).

## Common fields

| Field | Type | Notes |
|---|---|---|
| `configVersion` | int | Job document format, `2` in releases 0.2 and 0.3. The current release and n-1 are accepted (missing = 1), and n-1 documents are stored in the current format. A document from a newer release is refused. See [VERSIONING.md](VERSIONING.md) |
| `name` | string | Unique within the ORG; `[A-Za-z0-9][A-Za-z0-9_.-]*` |
| `org` | string | Tenant that owns the job. Set by the server from the caller's ORG for tenant users; the App owner names it (default `default`). See [TENANCY.md](TENANCY.md) |
| `bu` | string | Business unit inside the ORG; must be registered. Required unless the caller can edit exactly one BU |
| `public`, `publicId` | bool, string | Read only for BU editors. A public job's report is readable at `/#/public/<publicId>` without signing in (status and timings only) |
| `type` | `api` \| `ui` | |
| `enabled` | bool | Disabled jobs are not scheduled |
| `schedule` | `{intervalSeconds}` or `{cron}` | Interval ≥ 10 s. Cron uses 5 fields in UTC, plus `@hourly`, `@daily` and similar |
| `centers` | string[] | Monitoring centers that run the job, each independently |
| `timeoutMs` | int | Whole check or journey; default 30000 |
| `maxAttempts` | int | How many times a run may be retried on another worker after a worker dies; default 2 |
| `assertions` | array | See below. For UI jobs, use `assert*` steps instead |
| `metrics` | string[] | Which metric groups to collect; empty means all |
| `labels` | object | Added to every metric (Prometheus label names) |
| `sinks` | array | Where metrics go (see below) |

## Secrets

Reference secrets instead of putting values in jobs:

| Reference | Resolved by | Where the value lives |
|---|---|---|
| `${secret:NAME}` or `"...Secret": "NAME"` | orchestrator | Internal encrypted store, in the job's own ORG and BU (Secrets page / `PUT /v1/secrets/{org}/{bu}/NAME`) |
| `${secret:vault:secret/data/app#field}` or `"...Secret": "vault:secret/data/app#field"` | orchestrator → Vault | HashiCorp Vault KV v2. For tenant ORGs only under the prefixes the App owner allowed (same for `aws-sm:`, `gcp-sm:`, `azure-kv:`) |
| `${local:NAME}` / `"...Secret": "local:NAME"` | the monitoring center | `SYNMON_LOCAL_SECRETS_FILE` inside that data center; never leaves it  Tenant ORGs only under App-owner-allowed prefixes (same for `env:`), because centers are shared |
| `${env:NAME}` | the monitoring center | the worker container's environment |

The API works out which secrets a job uses and returns them as `secrets`. Only the worker holding a run's lease receives those values.

## API checks (`type: "api"`)

```json
"api": {
  "method": "POST",
  "url": "https://svc.example.com/v1/search",
  "query": { "q": "x" },
  "headers": { "Authorization": "Bearer ${secret:svc-token}" },
  "body": { "any": "json" },                // or a string
  "timeoutMs": 10000,                       // overrides job timeout for the request
  "followRedirects": true, "maxRedirects": 5,
  "expectJson": false,                      // parse body as JSON even without a JSON content type
  "tls": {
    "minVersion": "TLSv1.2", "maxVersion": "TLSv1.3",
    "insecureSkipVerify": false,
    "caSecret": "internal-ca-pem",
    "clientCertSecret": "mtls-cert", "clientKeySecret": "mtls-key",
    "servername": "svc.internal"
  },
  "extract": [
    { "name": "count", "jsonPath": "$.results.length" },
    { "name": "state", "jsonPath": "$.status", "metric": false }   // kept in the run output only
  ]
}
```

**JSONPath** supports `$`, `.key`, `['key']`, `[0]`, `[-1]`, `[*]`, `..key`, filters such as `[?(@.kind == 'x')]` and `[?(@.price > 10)]`, and `.length`.

**Assertions**

```json
{ "name": "http 200",   "source": "status",   "op": "eq", "value": 200 }
{ "name": "fast",       "source": "latency",  "op": "lt", "value": 800 }
{ "name": "up",         "source": "jsonpath", "path": "$.status", "op": "eq", "value": "UP" }
{ "name": "json",       "source": "header",   "path": "content-type", "op": "contains", "value": "json" }
{ "name": "body",       "source": "body",     "op": "matches", "value": "OK|ready" }
{ "name": "cert",       "source": "certExpiryDays", "op": "gt", "value": 14 }
```

Operators: `eq ne gt gte lt lte contains notContains matches exists notExists in`. A check succeeds when every assertion passes. With no assertions, it succeeds when the status is below 400.

**Metrics** (`metrics` filter names, then the metric produced):

| Filter | Metric |
|---|---|
| `duration_ms`, `dns_ms`, `connect_ms`, `tls_ms`, `ttfb_ms`, `download_ms` | `synmon_http_<name>` |
| `status_code` | `synmon_http_status_code` |
| `response_bytes` | `synmon_http_response_bytes` |
| `cert_expiry_days` | `synmon_tls_cert_expiry_days` |
| `assertions` | `synmon_assertion_passed{assertion}` |
| `extracted` | `synmon_extracted_value{field}` (numbers and booleans) |

## UI journeys (`type: "ui"`, Playwright)

```json
"ui": {
  "browser": "chromium",                       // chromium | firefox | webkit
  "viewport": { "width": 1366, "height": 768 },
  "defaultTimeoutMs": 15000,                   // per step unless the step sets timeoutMs
  "credentials": { "usernameSecret": "u", "passwordSecret": "p" },   // HTTP basic auth
  "headers": { "X-Env": "synthetic" },
  "ignoreHTTPSErrors": false,
  "screenshotOnFailure": true,                 // saved under SYNMON_ARTIFACTS_DIR in the center
  "network": {
    "widgets": [ { "name": "orders-widget", "urlPattern": "/api/orders" } ],
    "capture": false, "include": ["/api/"]     // time every matching request
  },
  "steps": [ ... ]
}
```

**Selectors.** Each selector has a `type` (the kind of path) and a `value` (the path itself):

| `type` | Example | Notes |
|---|---|---|
| `css` | `{ "type": "css", "value": "#login button.primary" }` | |
| `xpath` | `{ "type": "xpath", "value": "//input[@type='password']" }` | |
| `text` | `{ "type": "text", "value": "Sign out", "exact": true }` | |
| `role` | `{ "type": "role", "value": "button", "name": "Sign in" }` | ARIA role + accessible name |
| `testid` | `{ "type": "testid", "value": "orders-table" }` | `data-testid` |
| `label` | `{ "type": "label", "value": "Email" }` | |
| `placeholder` | `{ "type": "placeholder", "value": "Search" }` | |
| `alt` | `{ "type": "alt", "value": "Company logo" }` | |
| `title` | `{ "type": "title", "value": "Close" }` | |
| `id` | `{ "type": "id", "value": "submit" }` | |

Add `"nth": 2` or `"first": true` to pick one element out of several matches.

**Steps.** Every step accepts `name`, `timeoutMs`, `optional` (if true, a failure is recorded but the journey continues) and `metrics: ["page_timing"]`.

| `action` | Fields | Meaning |
|---|---|---|
| `goto` | `url`, `waitUntil` (`load` \| `domcontentloaded` \| `networkidle` \| `commit`) | Navigate. Page timings are collected afterwards |
| `click`, `dblclick`, `hover`, `check`, `uncheck` | `selector` | |
| `fill` | `selector`, `value` or `valueSecret` | Replace the field's value |
| `type` | `selector`, `value`/`valueSecret`, `delayMs` | Type key by key |
| `press` | `key`, optional `selector` | e.g. `Enter` |
| `select` | `selector`, `value` | `<select>` option(s) |
| `waitFor` | `selector`, `state` (`visible` \| `attached` \| `hidden` \| `detached`) | |
| `waitForLoad` | `state` (`load` \| `domcontentloaded` \| `networkidle`) | Wait for the page to load |
| `waitForUrl` | `url` (substring, or `re:<regex>`) | |
| `waitForResponse` | `urlPattern` (substring or `re:<regex>`), `status`, `responseName` | Measures how long a query took (`synmon_ui_response_ms`). Also matches a response triggered by the previous step |
| `assertText` | `selector`, `op` (`contains` \| `eq` \| `matches` \| `notContains`), `value` | Retries until the timeout |
| `assertVisible`, `assertHidden` | `selector` | |
| `assertTitle`, `assertUrl` | `op`, `value` | |
| `frame` | `selector` of an `<iframe>` | Following steps run inside the frame |
| `mainFrame` | | Back to the page |
| `collectPageMetrics` | | Record page timings now |
| `sleep` | `ms` | Avoid when you can; prefer the `waitFor*` steps |

**UI metrics** (`metrics` filter names):

| Filter | Metrics |
|---|---|
| `step_duration_ms` | `synmon_ui_step_duration_ms{step}` (plus `synmon_ui_step_passed{step}`, always) |
| `journey_duration_ms` | `synmon_ui_journey_duration_ms` |
| `page_timing` | `synmon_ui_page_{ttfb,dom_content_loaded,load,fcp,lcp}_ms{step}`, `synmon_ui_page_cls`, `synmon_ui_page_transfer_bytes` |
| `network` | `synmon_ui_request_duration_ms{request,method,status}` for widgets and captured requests, `synmon_ui_requests_failed` |
| `frames` | `synmon_ui_frame_load_ms{frame}`, `synmon_ui_frame_ttfb_ms{frame}` for every constituent iframe |
| `errors` | `synmon_ui_js_errors` |

## Labels added to every metric

`job_name`, `job_type`, `center`, then the job's `labels`, then any labels on the individual metric. On a clash, these reserved labels win over job labels, and job labels win over metric labels. These metrics are always sent: `synmon_check_success` (1/0), `synmon_check_status{status}`, `synmon_check_attempt`, `synmon_check_duration_ms`.

## Sinks

```json
{ "type": "prometheus_remote_write", "url": "https://prom.example.com/api/v1/write",
  "auth": { "type": "basic", "usernameSecret": "prom-user", "passwordSecret": "prom-pass" },
  "headers": { "X-Scope-OrgID": "tenant-a" } }

{ "type": "otlp", "url": "https://otel-collector:4318",
  "auth": { "type": "bearer", "tokenSecret": "otel-token" } }

{ "type": "file", "path": "debug/payments.jsonl" }   // JSON lines under SYNMON_FILE_SINK_DIR on the reporter
```

Tenant ORGs may push only to public `https` endpoints (no `file` sinks, no private or cluster-internal addresses) unless the App owner allowed more for the ORG.

`auth.type` can be `none`, `basic`, `bearer` or `header` (`headerName` + `tokenSecret`). `tlsInsecureSkipVerify: true` is available for lab endpoints only. Sink credentials are resolved by the reporter and are never sent to workers.

## Trying a job without an orchestrator

```bash
cd monitoring-center
node src/cli.js ../examples/jobs/api-health.json my-secrets.json   # {"payments-api-token": "..."}
```
