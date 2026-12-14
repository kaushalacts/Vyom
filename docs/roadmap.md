# Roadmap

Vyom answers one question for a CDN-heavy site: *which media assets carry the bandwidth, and how
much would optimizing them save?* This page records what is built and what comes next.

## Done

| Milestone | What it delivered | PR |
|---|---|---|
| M1 | Project foundation: models, configuration, SQLite persistence, CLI skeleton | #1 |
| M2 | Azure Blob Storage connector: streaming inventory, ranged downloads; account key, SAS or Microsoft Entra ID | #2 |
| M3 | Akamai connector: per-URL edge bytes and hits from the Reporting API v1 URL reports, EdgeGrid-signed | #3 |
| M4 | Correlation engine: CDN URLs to storage keys through rules, direct matching and per-host mappings learned from the data | #4 |
| M5 | Scan pipeline, impact scoring and reports (`vyom scan`, `vyom report`) | #5 |
| — | Secret scanning (gitleaks) and hardened `.gitignore` | #6 |
| M6 | Pure-Go image optimizer with an SSIM/PSNR quality gate; `vyom optimize` with dry run, apply and rollback | #7 |
| M7 | Calibration: size ratios learned from measured encodes; exact measurements reused by later scans | #8 |
| M8 | Authenticated REST API: scoped tokens, write endpoints, OpenAPI document | #9 |
| M9 | Dashboard built into `vyom serve` | #10 |
| CI | Lint, race tests, vulnerability scanning and cross-builds on every pull request | #11 |
| — | Bilingual logo, dashboard branding, README screenshot | #12 |
| M10 | Container image, Docker Compose, Prometheus metrics, tagged releases | #13 |
| — | First release, `v0.2.0`: binaries and container image | — |
| M11 | Amazon S3 and S3-compatible storage (MinIO, Cloudflare R2): static keys or the AWS default credential chain | #18 |
| M12 | Helm chart for Kubernetes: hardened single-replica Deployment, PVC, Ingress, ServiceMonitor, NetworkPolicy, `helm test` | #21 |
| — | README and tests: any CDN pairs with any storage | #22 |
| — | `provider add` and `doctor` refuse connector types that are not built yet | #23 |
| — | Releases publish the Helm chart to `oci://ghcr.io/kaushalacts/charts/vyom` | #24 |
| — | Release `v0.3.0`: binaries, image and the first published Helm chart | — |
| M13 | Amazon CloudFront connector: per-URL requests and bytes from standard logs in S3 | #26 |
| M14 | Cloudflare connector: GraphQL Analytics API, or Logpush HTTP request logs in R2/S3 | #PR |

## Next

Work happens in this order, one pull request per step. Each step is merged with CI green
before the next one starts.

| # | Step | Status |
|---|---|---|
| 1 | Validation with real accounts (below) | **Blocked:** needs Akamai, CloudFront or Cloudflare, and Azure or S3 credentials. Deferred, not dropped |
| 2 | Fastly connector | **Next** |
| 3 | Google Cloud Storage connector | Planned |
| 4 | CloudFront real-time logs (Kinesis) as a second source | Planned |

Each new CDN connector implements `cdn.Provider`, is tested against a fake built from the
provider's documentation, joins `cdnFakes` in `internal/scan/pairing_test.go` (so it pairs with
every storage), and is registered in `cdnFactories` in `internal/provider/registry.go`, which is what makes
`provider add` accept it.

### Validation with real accounts

Every connector so far has been tested against fakes built from the providers' documentation,
not against live accounts. Vyom needs a run against a real Akamai account and a real Azure
container or S3 bucket (a scan and an optimize dry run, which write nothing). In particular:

- the Akamai URL reports' field names and value formats, which the documentation shows only in
  part;
- the Cloudflare GraphQL dataset limits and per-path fields on each plan, and the Logpush
  file names and timestamp formats of a real job;
- how real CDN paths map to blob keys, and how much traffic correlation matches;
- calibration with real images instead of synthetic ones.

### Later

- **Formats:** AVIF output; reporting for video and other media, which is measured today but
  not optimized.
- **Serving optimized copies:** guidance or automation for CDN content negotiation
  (`Accept: image/webp`), which Vyom does not change today.

### Known limits

- Akamai URL reports return at most the top 25,000 URLs per window and keep 92 days of data.
  Larger windows are marked partial.
- CloudFront traffic comes from standard logs, delivered up to an hour late; logs partitioned
  into folders by standard logging v2, and JSON or Parquet logs, are not read yet.
- Cloudflare GraphQL figures are estimates from sampled data, and how far back they go depends
  on the plan; Logpush (exact counts) needs an Enterprise plan.
- Optimized copies drop EXIF and ICC metadata.
- The image optimizer handles JPEG, PNG and WebP input.

Suggestions and priorities are welcome as issues or pull requests; see
[CONTRIBUTING.md](../CONTRIBUTING.md).
