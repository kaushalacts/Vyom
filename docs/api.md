# Dashboard, REST API and metrics

`vyom serve` starts all three on `http://127.0.0.1:8080` by default.

## Dashboard

`vyom serve` serves a dashboard at `/`. Sign in under **Settings**
with a token (`vyom token create --name dashboard --scope read`); actions appear only when the
token's scope allows them (`scan` to start scans and dry runs, `apply` to write copies and roll
back). With `server.auth: none` the dashboard is readable without a token.

- **Overview:** projected savings, media traffic, share matched to storage, opportunities,
  where the media traffic goes, savings by impact class, top assets, warnings and the
  projection basis.
- **Assets:** every asset of a scan, sortable and paged. **Scans:** history and a form to start
  one; progress updates live. **Optimize:** dry run or apply the top opportunities, follow the
  job, read its manifest, roll it back. **Calibration:** built-in vs measured ratios.

The dashboard is three embedded files with no dependencies. It is served with a strict
Content-Security-Policy (same-origin scripts and styles only, no inline code, no form
submissions), renders every value as text, keeps the token in `sessionStorage` for the tab only,
and sends it as a Bearer header (no cookies). Every chart has a "Show as table" view.

## REST API

The OpenAPI document is at `/api/v1/openapi.yaml`.

```bash
./vyom token create --name dashboard --scope read          # shown once; store it
./vyom token create --name ci --scope scan --expires 720h
./vyom serve

TOKEN=vyom_...
curl -H "Authorization: Bearer $TOKEN" localhost:8080/api/v1/impacts/top?limit=10
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
     -d '{"from":"2026-11-01","to":"2026-11-29"}' localhost:8080/api/v1/scans   # 202 + Location
```

| Scope | Allows |
|---|---|
| `read` | Scans, assets, impacts, reports (`/report?format=csv`), calibration, jobs, manifests, policies, providers |
| `scan` | `read` + start scans (`POST /scans`), dry-run optimize jobs, provider checks |
| `apply` | `scan` + `POST /optimizations` with `"apply": true`, and rollback |
| `admin` | Everything, including adding/removing providers and creating/deleting policies |

- **Tokens** are `vyom_` + 32 random bytes; only a SHA-256 hash is stored. They can be created,
  listed and revoked only from the CLI, so a leaked API token cannot mint new ones. Revocation is
  immediate. The access log records the token ID, never the token or the query string.
- **Background jobs.** Scans and optimize jobs answer `202 Accepted` with the job and a
  `Location` to poll. One scan and one optimize job run at a time (`409` otherwise). Stopping
  the server cancels running jobs and records them as cancelled.
- **Input.** Bodies must be `application/json` (`415` otherwise), at most 1 MiB (`413`), and
  unknown fields are rejected. Provider credentials must be environment variable *names*;
  anything that looks like a secret value is refused.
- **`server.auth: none`** opens reads without a token for local use; writes still need a
  token, and it is refused unless `server.host` is a loopback address.

## Metrics

`/metrics` serves Prometheus metrics to a token with the `read` scope:

| Metric | What it measures |
|---|---|
| `vyom_http_requests_total`, `vyom_http_request_duration_seconds` | Requests and latency by method, route pattern and status |
| `vyom_jobs_total`, `vyom_job_duration_seconds`, `vyom_jobs_running` | Scans, optimize jobs and rollbacks started through the API, by outcome |
| `vyom_latest_scan_bytes{kind}` | CDN, media, matched and potential-savings bytes of the latest completed scan |
| `vyom_latest_scan_assets{kind}`, `vyom_latest_scan_partial`, `vyom_latest_scan_finished_timestamp_seconds` | Assets and opportunities, partial flag, freshness |
| `vyom_build_info`, `go_*`, `process_*` | Version, runtime and process |

Labels use route patterns (`/api/v1/scans/{id}`), never raw paths, so the series count stays
bounded. The scan gauges are read from the database at scrape time, so they include scans run
from the CLI. To scrape with Compose, see [deployment.md](deployment.md#prometheus).
