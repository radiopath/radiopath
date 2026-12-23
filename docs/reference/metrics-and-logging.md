# Metrics and logging

## Logging

`log/slog` as JSON on stderr, nothing else: startup, coverage jobs, warnings,
errors that produce a 5xx, and the [audit log](#audit-log). There is
deliberately no access log — ordinary page views, map tiles and health checks
leave no trace.

**If you want per-request logs, the reverse proxy in front of Radiopath has to
produce them.** That is the only place they exist. The application will not grow
an access log: it would duplicate what the proxy already writes, and the tile
endpoint alone would bury every other line.

Note that `kubectl logs deploy/radiopath` follows a single pod out of several.
Use the label and prefix the pod name:

```sh
kubectl -n radiopath-production logs -l app.kubernetes.io/component=web -f --prefix
```

## Audit log

Lines with `"msg":"audit"` tell who did what. Every operation that changes
something writes one, successful or not: logins, account changes, sites,
antennas, links, coverages, shares, API tokens and the actions of the admin
panel. So do PDF reports, visits to shared pages, refused API tokens and
requests refused with 403. Other reads are logged at `debug` level only.

| Field | Content |
|---|---|
| `op`, `status` | the operation and the HTTP status. API operations have their ID from `/api/openapi.json` (`update-link`); the rest is `admin-…`, `report-…`, `image-…`, `composite-…`, `events-coverage` and `api-token-refused` |
| `actor` | `type` (`user`, `operator` for the admin panel, `anonymous`), for users also `id` and `name` |
| `api_token` | ID of the API token, when one was used |
| `remote` | client address (needs `RADIOPATH_TRUST_PROXY` behind a proxy) |
| `id` | the object: from the path, newly created, or behind the share link; its kind is in `op` |
| `before`, `after` | old and new state, present only when the change was saved: `after` alone is a new object, `before` alone a deleted one |
| `position_changed` | whether an update moved the site |
| `expires_at` | end of a share |
| `count` | how many sessions were logged out |
| `login`, `target` | the name entered at login; the account a request without a login, or an admin action, is about |
| `outcome`, `reason` | what really happened where the answer does not say (registration, reset mail); why a token was refused |

Passwords, tokens, share URLs, email addresses and the coordinates of sites are
never logged. User names, client addresses and the names users give their
objects are, so treat the log as personal data.

With Loki, for example, every change of one link and all failed logins:

```logql
{namespace="radiopath-production"} | json | msg="audit" | op=~".*-link" | id="42"
{namespace="radiopath-production"} | json | msg="audit" | op="create-session" | status="401"
```

Limits:

- Audit lines have level `info`: with `RADIOPATH_LOG_LEVEL` set to `warn` or
  `error` there is no audit log, not even for failed logins.
- A line is written after the change is saved, so a crash in between loses it.
  With two changes of the same object at the same moment, `before` can be the
  state before both.
- `radiopath useradd` and `userdel` and changes made directly in the database do
  not appear. The hourly cleanup only logs how many unconfirmed accounts it removed.
- Radiopath keeps nothing itself. How long the lines last and who can change
  them is decided by where the logs are collected.

## Metrics

Prometheus on a **second listener** (`RADIOPATH_METRICS_LISTEN`, default
`:9090`), never on the public port: `/metrics` is in no Service and no Ingress,
so there is nothing to authenticate. Locally: `curl localhost:9090/metrics`.

Next to the `go_*` and `process_*` runtime metrics:

- `radiopath_http_requests_total{route,method,code,auth}` and
  `radiopath_http_request_duration_seconds{route}`. `route` is always a
  registered ServeMux pattern (`/coverages/{id}`, `/s/c/{token}/report.pdf`),
  never the path — that one carries ids, tile coordinates and share tokens. An
  unmatched request is `other`. `auth` is the credential the request carries,
  valid or not: `token` (an `Authorization` header), `session` (the session
  cookie) or `none`. `/coverages/{id}/events` is an SSE stream of minutes and
  always lands in the `+Inf` bucket.
- `radiopath_jobs_total{kind,result}` (done, failed, requeued) and
  `radiopath_job_duration_seconds{kind}`. The histogram covers successful
  jobs; a computation that hits its timeout is `result="failed"`.
- `radiopath_link_analyses_total{result}`, `radiopath_link_analysis_duration_seconds`.
- `radiopath_dem_tile_cache_total{kind,result}` — raise
  `RADIOPATH_DEM_CACHE_TILES` when the miss share is high. A tile that does not
  exist (sea) counts as a miss.
- `radiopath_s3_requests_total{result}`, `radiopath_map_tiles_total{result}`,
  `radiopath_logins_total{result}`.
- `radiopath_events_total{event}`: `registered`, `email_verified`,
  `password_reset`, `token_created`, `token_revoked`, `share_published`
  (created or extended) and `share_revoked`.
- Every known label value of the counters above exists from the start at 0, so
  a query never comes back empty just because nothing happened yet.
- Gauges read from the database on every scrape: `radiopath_users`,
  `radiopath_sites`, `radiopath_links`, `radiopath_sessions_active` (sessions
  that have not expired, so in practice those used in the last seven days) and
  `radiopath_coverages{job_state}` and `radiopath_jobs{kind,state}`, the
  queued ones being the queue depth (queued and running are always there, 0
  when empty). Also `radiopath_users_active{window}` (1d, 7d, 30d: users seen
  over a session or token, recorded at most once a minute),
  `radiopath_antennas`, `radiopath_api_tokens` (not expired),
  `radiopath_shares{kind}` (link, coverage; not expired) and
  `radiopath_maintenance` (1 while on). A database that is down leaves them out
  and logs a warning; the scrape still succeeds and everything else is still
  there.

**Query the gauges with `max`, not `sum`.** Every replica queries the same
database and reports the same numbers, so `sum` multiplies them by the replica
count. The counters and histograms are per pod and are summed as usual.

```promql
max by (kind) (radiopath_jobs{state="queued"})           # jobs waiting
max(radiopath_users_active{window="7d"})                 # weekly active users
sum(rate(radiopath_http_requests_total{auth="token",route=~"/api/.*"}[1h]))
sum(rate(radiopath_http_requests_total{code=~"5.."}[5m]))
histogram_quantile(0.9, sum by (le) (rate(radiopath_job_duration_seconds_bucket{kind="coverage"}[1h])))
```
