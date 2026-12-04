# Deployment

## Docker

The image is a static binary on distroless, running as a non-root user with the database on
the `/data` volume.

```bash
docker run -d --name vyom -p 127.0.0.1:8080:8080 -v vyom-data:/data \
  --env-file .env ghcr.io/kaushalacts/vyom:latest
docker exec vyom /vyom token create --name me --scope admin   # sign in to the dashboard with it
docker exec vyom /vyom provider add storage azure_blob --name prod \
  --option account=<account> --option container=<container> --credential account_key_env=VYOM_AZURE_KEY
```

## Compose

`compose.yaml` also hardens the container (read-only filesystem, all capabilities dropped,
`no-new-privileges`):

```bash
cp .env.example .env          # fill in only the credentials you use
docker compose up -d
docker compose exec vyom /vyom token create --name me --scope admin
```

Configuration comes from environment variables (`VYOM_*`) or a `vyom.yaml` mounted at
`/data/vyom.yaml`. Inside a container the server listens on all interfaces, so API tokens stay
required; publish the port only on `127.0.0.1` or behind a TLS-terminating proxy. The image's
health check runs `vyom healthcheck`, which needs no shell.

## Prometheus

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
