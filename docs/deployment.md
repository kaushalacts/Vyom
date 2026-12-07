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

## Kubernetes

A Helm chart is in `deploy/helm/vyom`. It runs one replica (the database is SQLite on a
PersistentVolumeClaim, so pods are replaced, never run side by side) with the same hardening as
Compose: non-root, read-only root filesystem, all capabilities dropped, `RuntimeDefault` seccomp
and no service-account token.

Each release publishes the chart to `oci://ghcr.io/kaushalacts/charts/vyom` and attaches it to
the GitHub Release. The chart version equals the Vyom version, so chart `0.3.0` deploys image
`0.3.0`. To install from a checkout instead, use `helm install vyom deploy/helm/vyom`.

```bash
kubectl create secret generic vyom-credentials \
  --from-literal=VYOM_AKAMAI_CLIENT_TOKEN=... --from-literal=VYOM_AZURE_KEY=...
helm install vyom oci://ghcr.io/kaushalacts/charts/vyom --version 0.3.0 \
  --set credentials.existingSecret=vyom-credentials
kubectl exec deploy/vyom -- /vyom token create --name me --scope admin
kubectl port-forward svc/vyom 8080:8080        # dashboard on http://127.0.0.1:8080
helm test vyom                                 # checks /api/v1/health through the Service
```

Every key of the credentials Secret becomes an environment variable, so provider configs
reference them by name as usual (`--credential account_key_env=VYOM_AZURE_KEY`). Settings for
`vyom.yaml` go under `config:` in the values and are mounted at `/etc/vyom/vyom.yaml`; the chart
sets the database path, listen address and port itself.

| Value | Default | |
|---|---|---|
| `image.tag` / `image.digest` | chart `appVersion` | Image to run; a digest takes precedence |
| `persistence.enabled`, `.size`, `.existingClaim` | `true`, `5Gi` | The claim is kept on uninstall (`persistence.retain`) |
| `credentials.existingSecret` | | Secret whose keys become environment variables |
| `config` | `{}` | Contents of `vyom.yaml` |
| `ingress.enabled` | `false` | Put TLS in front: API tokens travel in headers |
| `serviceMonitor.enabled` | `false` | Prometheus Operator; needs `serviceMonitor.tokenSecret.name` holding a read token |
| `networkPolicy.enabled` | `false` | Ingress to port 8080 from the namespace, or from `networkPolicy.from` |
| `resources.limits.memory` | `1Gi` | Raise with `config.optimization.concurrency` |

See `deploy/helm/vyom/values.yaml` for the rest.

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
and build provenance attached. Once the image is pushed, the Helm chart is packaged with the
tag's version as both chart version and `appVersion`, pushed to
`oci://ghcr.io/kaushalacts/charts/vyom` and attached to the release.
