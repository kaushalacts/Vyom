<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/vyom-logo-dark.svg">
    <img src="docs/brand/vyom-logo-light.svg" alt="Vyom: CDN media observability" width="420">
  </picture>
</p>

<p align="center">
  <b>Find the media assets eating your CDN bandwidth, and shrink them safely.</b>
</p>

<p align="center">
  <a href="https://github.com/kaushalacts/Vyom/actions/workflows/ci.yml"><img src="https://github.com/kaushalacts/Vyom/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/kaushalacts/Vyom/actions/workflows/secret-scan.yml"><img src="https://github.com/kaushalacts/Vyom/actions/workflows/secret-scan.yml/badge.svg?branch=main" alt="Secret scan"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go" alt="Go 1.27+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
</p>

<p align="center">
  <img src="docs/images/dashboard-overview.png" alt="Vyom dashboard overview: 6.36 TB projected savings out of 6.80 TB of media traffic, savings by impact class, and the top assets by priority" width="900">
</p>

## Why

Our CDN bill doubled overnight, from ~15 TB to ~30 TB a month. No single image looked guilty:
they were 300 KB–1 MB each. But some were requested *millions* of times.

**Vyom** (व्योम, "sky") joins CDN traffic with your storage inventory to tell you exactly
**which assets cost you bandwidth, why, and how much you'd save** by optimizing them. Then it
optimizes them, without touching the originals.

> A 900 KB image requested 10 times is noise. Requested 5 million times, it's **critical**.

## Features

- 🔌 **Connects** any CDN to any storage, read-only: Akamai, CloudFront or Cloudflare with Azure Blob Storage, Amazon S3, Cloudflare R2 or MinIO
- 🧭 **Correlates** CDN URLs to stored objects, learning path mappings on its own
- 📊 **Ranks** assets by impact: delivered bytes × requests × projected savings
- 🪄 **Optimizes** to WebP with an SSIM/PSNR quality gate, in pure Go (no cgo)
- 🛡️ **Safe by default**: dry runs, new copies only, manifests and one-command rollback
- 🖥️ **Dashboard, REST API and Prometheus metrics** in one static binary

## Quick start

**Try it with no accounts.** A fake Akamai and Azure with a retail dataset:

```bash
demo/run.sh
```

**Or point it at your own** (needs Go 1.27+ to build from source):

Vyom pairs **one CDN** (where the traffic comes from) with **one or more storage providers**
(where the images live). Any CDN works with any storage, so add the ones your company uses:

| CDN (traffic) | Storage (images) |
|---|---|
| Akamai | Azure Blob Storage |
| Amazon CloudFront (standard logs in S3) | Amazon S3, Cloudflare R2, MinIO (`s3`) |
| Cloudflare (GraphQL Analytics API, or Logpush to R2/S3) | *Google Cloud Storage: planned* |
| *Fastly: planned* | |

```bash
go build -o vyom ./cmd/vyom
./vyom init                                   # creates vyom.yaml + vyom.db

# 1. Storage: where your images live. Pick yours; add more than one if you use several.
./vyom provider add storage azure_blob --name prod --option account=<acct> --option container=<c>
./vyom provider add storage s3 --name prod --option bucket=<bucket> --option region=<region>

# 2. CDN: where your traffic comes from.
./vyom provider add cdn akamai --name prod --option host=<akab-….akamaiapis.net> --option cp_codes=<code> \
  --credential client_token_env=VYOM_AKAMAI_CLIENT_TOKEN \
  --credential client_secret_env=VYOM_AKAMAI_CLIENT_SECRET \
  --credential access_token_env=VYOM_AKAMAI_ACCESS_TOKEN
./vyom doctor                                 # check connectivity

# 3. Scan: one CDN, and every storage it serves from (repeat --storage).
./vyom scan --cdn <id> --storage <id> --from 2026-11-01 --to 2026-11-29
./vyom report                                 # what to fix, and what it's worth
./vyom optimize                               # dry run: measure real savings
./vyom optimize --apply                       # write optimized copies
./vyom serve                                  # dashboard on http://127.0.0.1:8080
```

Prefer containers? `docker compose up -d`, or `helm install vyom oci://ghcr.io/kaushalacts/charts/vyom` on Kubernetes.
See [deployment](docs/deployment.md).

## Docs

| | |
|---|---|
| [How it works](docs/how-it-works.md) | Impact scoring, correlation, scans, optimization, calibration, safety |
| [Providers](docs/providers.md) | Azure Blob, S3, Akamai, CloudFront and Cloudflare setup, auth and limits |
| [Configuration](docs/configuration.md) | `vyom.yaml`, secrets, CLI reference |
| [Dashboard & API](docs/api.md) | Dashboard, REST API, tokens and Prometheus metrics |
| [Deployment](docs/deployment.md) | Docker, Compose, Kubernetes (Helm), releases |
| [Demo](demo/README.md) | The offline demo dataset |
| [Roadmap](docs/roadmap.md) | What's done and what's next |

## Contributing

Issues and PRs welcome. See [CONTRIBUTING.md](CONTRIBUTING.md). Licensed under [Apache 2.0](LICENSE).

<p align="center"><sub><b>Observe → Understand → Optimize → Verify</b></sub></p>
