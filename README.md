<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/vyom-logo-dark.svg">
    <img src="docs/brand/vyom-logo-light.svg" alt="Vyom: CDN media observability" width="420">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/kaushalacts/Vyom/actions/workflows/ci.yml"><img src="https://github.com/kaushalacts/Vyom/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/kaushalacts/Vyom/actions/workflows/secret-scan.yml"><img src="https://github.com/kaushalacts/Vyom/actions/workflows/secret-scan.yml/badge.svg?branch=main" alt="Secret scan"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go" alt="Go 1.27+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
</p>

**Vyom** (व्योम — sky, space, vast expanse) is an open-source CDN media observability and optimization platform.

> **Tagline:** "Find the media assets consuming your CDN bandwidth."

<p align="center">
  <img src="docs/images/dashboard-overview.png" alt="Vyom dashboard overview: 6.36 TB projected savings out of 6.80 TB of media traffic, savings by impact class, and the top assets by priority" width="900">
  <br>
  <sub>The built-in dashboard (<code>vyom serve</code>), shown with demo data.</sub>
</p>

## The Problem

A production incident revealed CDN bandwidth unexpectedly doubled from ~15 TB/month to ~30 TB/month. Investigation showed:

- Images stored in Azure Blob Storage served through a CDN
- Individual images: 300 KB–1 MB (some 700 KB–1 MB)
- Some assets requested hundreds of thousands to millions of times
- Aggregate bandwidth became massive, though no single file seemed problematic

A Go prototype identified images above a configurable size threshold and optimized them, achieving substantial size reductions while preserving visual quality.

Vyom generalizes this into a **vendor-neutral media observability and optimization platform**.

## Core Value Proposition

> **Tell me exactly which media assets are responsible for my CDN bandwidth, why they are expensive, and how much bandwidth I could save by optimizing them.**

Vyom answers five questions:

1. **How much media traffic is my CDN serving?**
2. **Which assets consume the most bandwidth?**
3. **Why did my CDN traffic increase?**
4. **How much could I potentially save by optimizing these assets?**
5. **Can Vyom safely optimize them without degrading quality?**

## Architecture

```
┌─────────────┐     ┌──────────────────┐     ┌────────────────────┐
│   CDN       │     │   Vyom Core      │     │  Object Storage    │
│  (Akamai)   │────▶│  (Correlation,   │────▶│  (Azure Blob,      │
│  CloudFront │     │   Impact, Policy)│     │   S3, GCS, R2)     │
│  Cloudflare)│     │                  │     │                    │
└─────────────┘     └──────────────────┘     └────────────────────┘
                           │                        │
                           ▼                        ▼
                    ┌──────────────────┐     ┌────────────────────┐
                    │   Reports &      │     │   Optimizer        │
                    │   Dashboard      │     │   (libvips)        │
                    └──────────────────┘     └────────────────────┘
```

### Pipeline

```
START
 ↓
Validate configuration
 ↓
Fetch CDN traffic
 ↓
Fetch storage inventory
 ↓
Normalize data
 ↓
Correlate CDN assets → storage objects
 ↓
Detect media (JPEG, PNG, WebP)
 ↓
Calculate impact (delivered bytes, requests, optimization potential)
 ↓
Persist results
 ↓
Generate report
 ↓
END
```

### Asset Impact Formula

Vyom **does not** use a simple size threshold. Instead, it calculates **Asset Impact** based on:

- `current_delivered_bytes` — bytes served in the scan window
- `request_count` — how often the asset was requested
- `projected_optimized_size` — estimated size after policy-based optimization
- `potential_savings = current_delivered_bytes - projected_delivered_bytes`
- `priority_score` — weighted combination (default: 50% savings, 30% delivered bytes, 20% requests)

A 900 KB image requested 10 times → low priority  
A 900 KB image requested 5M times → **critical priority**

## Features

### Milestone 1 (Current)
- [x] Go project structure with clean architecture
- [x] Domain models (Asset, TrafficRecord, ObjectMetadata, AssetImpact, OptimizationPolicy, etc.)
- [x] Provider interfaces (CDN, Storage, Optimizer)
- [x] SQLite persistence with migrations
- [x] Configuration (YAML + env vars + CLI overrides)
- [x] Structured logging with secret redaction
- [x] Error taxonomy (`providererr`)
- [x] Policy engine (validation, evaluation, impact scoring)
- [x] CLI (`vyom version`, `init`, `doctor`, `migrate`, `config`, `provider`, `policy`, `scan`, `report`, `optimize`, `serve`)
- [x] REST API skeleton (`/api/v1/health`, `/version`, assets, impacts, scans, optimizations, policies, providers); completed in M8
- [x] Docker support

### Milestone 2
- [x] Azure Blob Storage connector (`internal/storage/azureblob`): streaming listing, metadata, size-capped downloads
- [x] Auth via account key, SAS token, or Microsoft Entra ID (`az login`, managed identity, workload identity)
- [x] `vyom doctor` connectivity check; `vyom provider objects <id>` to browse a container

### Milestone 3
- [x] Akamai connector (`internal/cdn/akamai`): per-URL edge bytes and hits from the Reporting API, EdgeGrid-signed
- [x] `vyom doctor` connectivity check for Akamai; `vyom provider traffic <id>` shows top URLs by bytes

### Milestone 4
- [x] Correlation engine (`internal/correlate`): maps CDN URLs to storage objects with rules, direct matching, and per-host mappings learned from the data
- [x] `vyom correlate` previews coverage, learned mappings (as paste-ready rules), top assets and unmatched URLs

### Milestone 5
- [x] `vyom scan` runs the full pipeline and saves assets and impacts per scan (completed, partial, failed or cancelled)
- [x] Image dimensions read from the first 64 KiB of the top-traffic images, so savings include resizing
- [x] Impact scoring with policy decisions and plain-language reasons; `vyom report` as text, JSON or CSV, with optional cost estimates
- [x] REST API serves real results (`/api/v1/impacts`, `/assets`, `/scans`), scoped to the latest completed scan

### Milestone 6
- [x] Pure-Go optimizer (`internal/optimizer/imgopt`): JPEG/PNG/WebP in, WebP/JPEG/PNG out, EXIF orientation, resize to policy caps; WebP via libwebp transpiled to Go (no cgo)
- [x] Quality gate on every candidate: SSIM and PSNR against the resized original, plus minimum size reduction
- [x] `vyom optimize` (dry run by default), `--apply` writes new copies with create-only writes; manifest per job; `vyom optimize rollback` deletes only unchanged copies

### Milestone 7
- [x] Calibration (`internal/calibrate`): per-conversion size ratios learned from measured encodes (median, with resize and quality factored out); `vyom calibrate` shows built-in vs measured
- [x] Scans use an asset's own measured size when it was optimized at the current format and quality and is unchanged; reports state the projection basis

### Milestone 8
- [x] API tokens (`vyom token create|list|revoke`) with scopes read < scan < apply, and admin; only hashes stored
- [x] Write endpoints: start scans and optimize jobs (background, `202` + `Location`), rollback, providers, policies, provider checks, report (JSON/CSV), calibration
- [x] OpenAPI 3.1 document at `/api/v1/openapi.yaml`, tested against the router; strict JSON, body limits, security headers

### Milestone 9
- [x] Dashboard built into the binary (`vyom serve`, then open `/`): overview, assets, scans, optimize jobs with manifests and rollback, calibration, settings
- [x] No build step and no third-party code: one HTML page, one stylesheet, one script; strict Content-Security-Policy; light and dark themes

### Milestone 10 (Current)
- [x] Container image: static cgo-free binary on distroless, non-root, multi-arch (amd64, arm64), base images pinned by digest, built-in health check
- [x] `compose.yaml`: hardened Vyom service (read-only, no capabilities) and an optional Prometheus profile
- [x] Prometheus metrics at `/metrics`: HTTP, background jobs, latest-scan savings, build info, Go and process metrics
- [x] CI builds and runs the image on every pull request; tagged releases publish binaries with checksums and an image on ghcr.io with SBOM and provenance attestations
- [x] CI/CD (previously M11): lint, race tests, vulnerability and secret scanning on every pull request

### Planned Milestones
- **M12:** Helm chart / Kubernetes

## Quick Start

```bash
# Build
go build -o vyom ./cmd/vyom

# Initialize project (creates vyom.yaml and vyom.db)
./vyom init

# Check configuration
./vyom doctor

# Add an Azure Blob storage provider (see "Azure Blob Storage" below for auth options)
./vyom provider add storage azure_blob --name prod \
  --option account=<account> --option container=<container>
./vyom doctor                       # verifies it can list the container
./vyom provider objects <provider-id>

# Add an Akamai CDN provider (see "Akamai" below)
./vyom provider add cdn akamai --name prod \
  --option host=<akab-xxxx.luna.akamaiapis.net> --option cp_codes=<cp-code>[,<cp-code>...] \
  --credential client_token_env=VYOM_AKAMAI_CLIENT_TOKEN \
  --credential client_secret_env=VYOM_AKAMAI_CLIENT_SECRET \
  --credential access_token_env=VYOM_AKAMAI_ACCESS_TOKEN
./vyom provider traffic <provider-id> --from 2026-11-01 --to 2026-11-29

# Run a scan (providers from --cdn/--storage or providers.* in vyom.yaml)
./vyom scan --cdn <cdn-id> --storage <storage-id> --from 2026-11-01 --to 2026-11-29

# View the results
./vyom report                       # text; --format json | csv; --scan <id>

# Measure what optimization would achieve (writes nothing), then write copies
./vyom optimize                     # dry run: download, encode, measure
./vyom optimize --apply             # asks for confirmation; --yes in scripts
./vyom optimize rollback <job-id>   # delete the copies a job wrote
```

**Try it without accounts:** `demo/run.sh` starts a fake Akamai and Azure with a realistic
retail dataset and sets Vyom up against it. See [demo/README.md](demo/README.md).

## Azure Blob Storage

The connector is read-only. It needs permission to **list** the container and **read** blobs.

| Option | Required | Meaning |
|---|---|---|
| `account` | yes | Storage account name |
| `container` | yes | Blob container name |
| `prefix` | no | Only inventory blobs under this prefix, e.g. `images/` |
| `endpoint` | no | Service URL override (sovereign clouds, Azurite). `http` is accepted only for localhost |
| `public_base_url` | no | Base for object URLs, e.g. your CDN origin. Defaults to the container URL |
| `auth` | no | `shared_key`, `sas` or `entra_id`; inferred from the credential you set |
| `page_size` | no | Listing page size, 1–5000 (default 5000) |

**Authentication** (pick one):

```bash
# Microsoft Entra ID (recommended): no secret stored anywhere in Vyom.
# Uses AZURE_CLIENT_ID/AZURE_TENANT_ID/AZURE_CLIENT_SECRET, workload or managed identity, or `az login`.
# The identity needs the "Storage Blob Data Reader" role.
./vyom provider add storage azure_blob --name prod --option account=myacct --option container=images

# SAS token (needs r + l permissions on the container)
export VYOM_AZURE_SAS='sv=...&sp=rl&sig=...'
./vyom provider add storage azure_blob --name prod --option account=myacct --option container=images \
  --credential sas_token_env=VYOM_AZURE_SAS

# Storage account key
export VYOM_AZURE_KEY='<base64 key>'
./vyom provider add storage azure_blob --name prod --option account=myacct --option container=images \
  --credential account_key_env=VYOM_AZURE_KEY

# Local emulator (Azurite)
./vyom provider add storage azure_blob --name local --option account=devstoreaccount1 --option container=media \
  --option endpoint=http://127.0.0.1:10000/devstoreaccount1 --credential account_key_env=AZURITE_KEY
```

Tokens and keys are never stored or logged; error messages are redacted before they are printed.

## Akamai

Vyom reads per-URL traffic from the Reporting API's URL reports
(`urlbytes-by-url` and `urlhits-by-url`, v1). These are the only Akamai reports with a
URL dimension; the newer v2 traffic reports aggregate by CP code or hostname.

**Prerequisites**
- An EdgeGrid API client with **READ** access to the **Reporting API** (Akamai Control Center → Identity & Access → API clients). Its `.edgerc` gives you `host`, `client_token`, `client_secret` and `access_token`.
- The **Basic Traffic Reports** product on the account.
- The CP codes that serve your media.

| Option | Required | Meaning |
|---|---|---|
| `host` | yes | API hostname from `.edgerc`; must be `*.akamaiapis.net` |
| `cp_codes` | yes | Comma-separated CP codes to report on |
| `account_switch_key` | no | For partner or multi-account API clients |
| `url_scheme` | no | Scheme added to reported URLs (Akamai returns `host/path`); default `https` |
| `row_limit` | no | Max URLs per report, 1–25000 (default 25000) |

**Limits to know**
- URL reports return at most the **top 25,000 URLs** per window. When a window hits that cap, Vyom keeps what it got and marks the result partial; use shorter windows or split CP codes across providers.
- Data is kept for **92 days**, at day granularity.
- The API allows 120 requests per minute per account; Vyom retries 429 and 5xx responses with backoff.

## Correlation

Correlation answers "which stored object is this CDN URL?". CDN URLs and storage keys
rarely match exactly, so Vyom resolves each URL in three steps:

1. **Rules** from the `correlation:` section of `vyom.yaml`, first match wins.
2. **Direct**: the URL path is the storage key (`/products/a.jpg` → `products/a.jpg`).
3. **Learned** (on by default): for each hostname, Vyom finds stored objects with the same
   file name, works out which path prefix the CDN adds or removes, and accepts the mapping
   once at least two URLs agree (or one URL shares a directory as well as the file name).
   A mapping that fails on most URLs whose file name exists elsewhere is rejected as coincidence.

Query strings are ignored and URL variants (`?v=2`, `?imwidth=300`, several hostnames) are
added together into one asset. Non-media URLs (html, js, css…) are skipped. Paths without
a file extension are still matched, because many image services use IDs.

```bash
./vyom correlate --cdn <cdn-id> --storage <storage-id> [--storage <id>...] --from 2026-11-01 --to 2026-11-29
```

It reports how much of the media traffic was matched, the learned mappings as YAML you can
pin, the top assets, and unmatched URLs with a reason (`no_object`, `low_confidence`,
`ambiguous`).

**Rules** cover layouts that file names can't reveal:

```yaml
correlation:
  case_insensitive: false   # true if /Photo.JPG and photo.jpg are the same object
  auto_detect: true         # learn per-host mappings
  rules:
    # CDN path prefix -> storage key prefix
    - hosts: ["images.example.com", "*.cdn.example.com"]
      path_prefix: /assets
      key_prefix: media/
    # Resizing service with options in the path
    - name: cloudflare-images
      path_regex: '^/cdn-cgi/image/[^/]+/(?P<key>.+)$'
    # Original path in a query parameter (e.g. Next.js image optimizer)
    - name: next-image
      query_param: url
    # Several containers: send each host to its own storage provider
    - hosts: ["eu.example.com"]
      storage: prv_eu_storage_id
```

## Scans and reports

`vyom scan` runs the whole pipeline and saves the result:

1. Fetch per-URL CDN traffic for the window.
2. Stream the storage inventory, keeping only objects whose file name appears in traffic.
3. Correlate URLs to objects (see [Correlation](#correlation)).
4. Read image dimensions with a ranged read of the first 64 KiB (1 MiB retry for large EXIF
   blocks) of the images carrying 99% of the traffic. Nothing is downloaded in full;
   `--no-probe` skips this.
5. Evaluate each asset against the policy and score its impact. Only assets the policy would
   optimize get projected savings; others are still ranked by traffic, with the reason they were
   left alone. When dimensions are unknown, savings cover re-encoding only, never an assumed resize.
6. Save assets and impacts in one transaction.

A scan is recorded even when it fails or is cancelled (Ctrl-C). If the CDN reports only the top
URLs, the scan is marked **partial**. Warnings flag unmatched traffic, learned mappings to
review, and images whose dimensions could not be read.

`vyom report` shows traffic, matched share, projected savings, opportunity classes and the top
assets. `--format csv` is safe to open in a spreadsheet (formula-like cells are neutralized).
With `pricing.bandwidth_per_gb` set in `vyom.yaml`, it also estimates the value of the savings.

## Optimization

`vyom optimize` takes the highest-priority opportunities from a scan (default: the latest)
and, for each one:

1. Checks that the blob still has the ETag the scan saw; a changed blob is skipped.
2. Downloads it, applies the JPEG EXIF orientation, resizes to the policy's caps (never
   upscaling) and encodes to the policy's target format (WebP by default).
3. Decodes the result and compares it with the original at the output size: **SSIM** (luma,
   8x8 windows) and **PSNR** (RGB), flattened onto white. The candidate is rejected if either
   is below the policy minimum, or if it saves less than `min_reduction_percent`.
4. With `--apply`, writes it as a **new object** (`products/hero.jpg` -> `products/hero.webp`,
   see `optimization.output_key_template`). Writes are create-only at the storage service,
   so an existing object, including the original, is never replaced.

Every outcome is recorded in a manifest (`vyom optimize show <job>`, `vyom optimize list`) with
sizes, hashes, metrics and the ETag of each written copy. `vyom optimize rollback <job>` deletes
a copy only if that ETag still matches, so a copy someone changed afterwards is kept.

The job reports **measured** results: object sizes before and after, and the traffic the scan
window would have used had the CDN served the copies. Serving the copies (for example by
content negotiation on `Accept: image/webp` at the CDN) is a CDN configuration step that Vyom
does not change.

Writing needs a credential that can create and delete blobs: SAS permissions `c`, `w` and `d`,
or the **Storage Blob Data Contributor** role. Scans keep working with read-only credentials.

The encoder is pure Go: WebP uses libwebp transpiled to Go
([gen2brain/webp](https://github.com/gen2brain/webp)), so builds need no cgo. If a system
libwebp is installed it is used for speed; build with `-tags nodynamic` to always use the
built-in encoder. Metadata (EXIF, ICC profiles) is not copied to the optimized image.

## Calibration

Scans project savings with per-format size ratios: the encoded/original size at quality 80
without resizing (built in: JPEG->WebP 0.35, PNG->WebP 0.45, WebP->WebP 0.85). Real content
varies widely, so every `vyom optimize` run, including dry runs, records measurements that
make later scans more accurate:

- **Exact measurements.** When an asset was optimized at the current policy's target format
  and quality, and its blob is unchanged (same ETag), the next scan uses the measured size.
  A measured quality-gate rejection means zero savings for that asset.
- **Calibrated ratios.** Each measurement is turned back into a base ratio by dividing out
  the resize (output/input pixel area) and the quality factor. Once a conversion has 5
  samples, scans use the **median** instead of the built-in ratio. Rejected encodes count
  too, so ratios are not biased towards images that compress well.

`vyom calibrate` lists each conversion with its built-in ratio, measured median, middle 50%
range and which one is in use. Reports show the basis of their savings figures, and
`vyom scan --no-calibration` projects with the built-in ratios only.

A practical loop: `vyom scan`, `vyom optimize --limit 50` (dry run), `vyom scan` again.

## Configuration

Vyom uses a layered configuration system:

**Priority:** CLI flags → Environment variables → Config file (`vyom.yaml`) → Defaults

Example `vyom.yaml`:
```yaml
database:
  path: "vyom.db"

logging:
  level: "info"
  format: "json"

server:
  host: "127.0.0.1"
  port: 8080

providers:
  cdn:
    id: ""  # references provider in DB
  storage:
    id: ""

scan:
  days_back: 30
  timezone: "UTC"

policy:
  name: "default"

optimization:
  dry_run: true
  concurrency: 2
```

**Secrets are NEVER stored in the config file.** Provider credentials reference environment variable names:
```yaml
credentials:
  client_token_env: "VYOM_AKAMAI_CLIENT_TOKEN"
  client_secret_env: "VYOM_AKAMAI_CLIENT_SECRET"
  access_token_env: "VYOM_AKAMAI_ACCESS_TOKEN"
```

## CLI Reference

```
vyom --help

Available Commands:
  completion   Generate shell completion scripts
  config       Manage configuration (show, validate)
  doctor       Check provider connectivity and configuration
  init         Initialize a new Vyom project (config + database)
  migrate      Run database migrations
  optimize     Run optimization (dry-run by default)
  policy       Manage optimization policies (list, show, set, validate)
  provider     Manage provider configurations (add, list, remove, show)
  report       Generate reports from scan results
  scan         Run a scan (fetch traffic, inventory, correlate, analyze)
  serve        Start the REST API server
  version      Print version information
```

### Key Safety Principles

- **Dry-run by default:** `vyom optimize` never modifies production objects unless `--apply` is explicitly passed with confirmation
- **Never overwrites originals:** Optimized copies are written alongside originals with a new key
- **Manifest for audit/rollback:** Every optimization generates a manifest with hashes, quality metrics, and operation status
- **No secrets in logs/DB:** Credentials only live in environment variables; automatically redacted from all output

## Development

```bash
# Prerequisites: Go 1.27+, SQLite (modernc.org/sqlite is pure Go)

# Run tests
go test ./...

# What CI runs on every pull request (.github/workflows/ci.yml)
gofmt -l .                       # must print nothing
go mod tidy -diff && go mod verify
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
go test -race ./...
CGO_ENABLED=0 go build -tags nodynamic ./cmd/vyom   # also cross-built for linux/darwin/windows x amd64/arm64

# Build
go build ./cmd/vyom

# Run
./vyom version
```

## Project Structure

```
vyom/
├── cmd/vyom/           # CLI entry point
├── internal/
│   ├── api/            # REST API handlers
│   ├── cdn/            # CDN provider interfaces
│   ├── config/         # Configuration loading
│   ├── logging/        # Structured logging + redaction
│   ├── optimizer/      # Optimizer interfaces
│   ├── policy/         # Policy engine + impact scoring
│   ├── repository/     # Persistence interfaces + SQLite impl
│   ├── storage/        # Storage provider interfaces
│   ├── transport/      # Shared HTTP/logger interfaces
│   └── version/        # Build metadata
├── pkg/models/         # Shared domain models (no provider deps)
├── migrations/         # SQL migrations (embedded)
├── configs/            # Example configuration
├── deployments/        # Docker, Helm (future)
└── docs/               # Documentation (future)
```

## Run with Docker

The image is a static binary on distroless, running as a non-root user with the database on
the `/data` volume.

```bash
docker run -d --name vyom -p 127.0.0.1:8080:8080 -v vyom-data:/data \
  --env-file .env ghcr.io/kaushalacts/vyom:latest
docker exec vyom /vyom token create --name me --scope admin   # sign in to the dashboard with it
docker exec vyom /vyom provider add storage azure_blob --name prod \
  --option account=<account> --option container=<container> --credential account_key_env=VYOM_AZURE_KEY
```

Or with Compose (`compose.yaml`), which also hardens the container (read-only filesystem, all
capabilities dropped, `no-new-privileges`):

```bash
cp .env.example .env          # fill in only the credentials you use
docker compose up -d
docker compose exec vyom /vyom token create --name me --scope admin
```

Configuration comes from environment variables (`VYOM_*`) or a `vyom.yaml` mounted at
`/data/vyom.yaml`. Inside a container the server listens on all interfaces, so API tokens stay
required; publish the port only on `127.0.0.1` or behind a TLS-terminating proxy. The image's
health check runs `vyom healthcheck`, which needs no shell.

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
from the CLI. To scrape with Compose:

```bash
docker compose exec vyom /vyom token create --name prometheus --scope read > deploy/prometheus/vyom-token
docker compose --profile monitoring up -d     # Prometheus on http://127.0.0.1:9090
```

## Releases

Pushing a version tag (`git tag v0.2.0 && git push origin v0.2.0`) runs `.github/workflows/release.yml`:
tests, then `vyom_<version>_<os>_<arch>` archives for Linux, macOS and Windows on amd64 and
arm64 with `SHA256SUMS` on the GitHub Release, and a multi-arch image on
`ghcr.io/kaushalacts/vyom` tagged `<version>`, `<major>.<minor>` and `latest`, with an SBOM
and build provenance attached.

## Dashboard

![Vyom dashboard overview](docs/images/dashboard-overview.png)

`vyom serve` also serves a dashboard at `http://127.0.0.1:8080/`. Sign in under **Settings**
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

`vyom serve` starts the API (default `http://127.0.0.1:8080`). The OpenAPI document is at
`/api/v1/openapi.yaml`.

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

## Brand

Vyom · व्योम: one mark, two scripts. The English **V** hangs from the Devanagari headline
(शिरोरेखा, *shirorekha*), the line every Devanagari letter hangs from, just as व does, under a
**bindu** (बिन्दु): a star in the sky, the vantage point. One stroke of the V is heavy (an image
as delivered today) and one is light (the same image, optimized). The wordmark pairs **Vyom**
with **व्योम**.

Files are in [`docs/brand/`](docs/brand/): `vyom-mark.svg` (64 px tile), `vyom-favicon.svg`
(heavier strokes for 16 px), and `vyom-logo-light.svg` / `vyom-logo-dark.svg` (lockups). The
tile blue is `#257de0` (`#338ced` on dark), the dashboard's accent color.

## Security

- **No hardcoded credentials** — all secrets via environment variables
- **Automatic redaction** — tokens, signatures, SAS URLs, pre-signed URLs stripped from logs
- **SSRF protection** — URL validation on all outbound requests
- **No arbitrary command execution** — image processing via libvips (future), not shell
- **Input validation** — all user input validated at API boundary
- **Read-only by default** — optimization requires explicit `--apply` + confirmation

## License

Apache License 2.0 — see [LICENSE](LICENSE) for details.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.

## Roadmap

See [docs/roadmap.md](docs/roadmap.md) for detailed milestones.

---

**Vyom** — Observe → Understand → Optimize → Verify