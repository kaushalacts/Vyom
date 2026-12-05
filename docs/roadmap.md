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
| M11 | Amazon S3 and S3-compatible storage (MinIO, Cloudflare R2): static keys or the AWS default credential chain | #18 |
| M12 | Helm chart for Kubernetes: hardened single-replica Deployment, PVC, Ingress, ServiceMonitor, NetworkPolicy, `helm test` | — |

## Next

### Validation with real accounts

Every connector so far has been tested against fakes built from the providers' documentation,
not against live accounts. Before more features, Vyom needs a run against a real Akamai account
and a real Azure container or S3 bucket (a scan and an optimize dry run, which write nothing). In particular:

- the Akamai URL reports' field names and value formats, which the documentation shows only in
  part;
- how real CDN paths map to blob keys, and how much traffic correlation matches;
- calibration with real images instead of synthetic ones.

### First release

Tag `v0.2.0` to publish binaries and the container image (see [Releases](deployment.md#releases)).

### Planned

- **Helm chart publishing:** package the chart and push it to an OCI registry on release.
- **More CDNs:** CloudFront, Cloudflare and Fastly connectors behind the existing CDN interface.
- **More storage:** Google Cloud Storage behind the existing storage interface. (S3, R2 and
  MinIO are covered by the `s3` connector; dedicated `r2` and `minio` types are not needed.)
- **Formats:** AVIF output; reporting for video and other media, which is measured today but
  not optimized.
- **Serving optimized copies:** guidance or automation for CDN content negotiation
  (`Accept: image/webp`), which Vyom does not change today.

### Known limits

- Akamai URL reports return at most the top 25,000 URLs per window and keep 92 days of data.
  Larger windows are marked partial.
- Optimized copies drop EXIF and ICC metadata.
- The image optimizer handles JPEG, PNG and WebP input.

Suggestions and priorities are welcome as issues or pull requests; see
[CONTRIBUTING.md](../CONTRIBUTING.md).
