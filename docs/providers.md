# Providers

Vyom pairs one CDN with one or more storage providers, in any combination.

| Kind | Supported types | Planned |
|---|---|---|
| CDN | `akamai`, `cloudfront` | Cloudflare, Fastly |
| Storage | `azure_blob`, `s3` (also Cloudflare R2 and MinIO, through `endpoint`) | Google Cloud Storage |

`vyom provider add` refuses a type without a connector and lists the supported ones; `r2` and
`minio` point you to `s3`. `vyom doctor` flags any such provider saved by an earlier version, so
it can be removed.

## Azure Blob Storage

The connector is read-only for scans. It needs permission to **list** the container and **read** blobs.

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

Then `./vyom doctor` verifies it can list the container and `./vyom provider objects <id>` browses it.
Tokens and keys are never stored or logged; error messages are redacted before they are printed.

To write optimized copies (`vyom optimize --apply`), the credential also needs SAS permissions
`c`, `w` and `d`, or the **Storage Blob Data Contributor** role.

## Amazon S3 and S3-compatible storage

The `s3` connector works with Amazon S3 and with S3-compatible services through the `endpoint`
option: MinIO, Cloudflare R2, Ceph RGW. Scans need **list** and **read** access only.

| Option | Required | Meaning |
|---|---|---|
| `bucket` | yes | Bucket name |
| `region` | with static keys | Bucket region, e.g. `eu-west-1`. With the default chain it can come from `AWS_REGION` or the profile; with `endpoint` it defaults to `us-east-1` (R2: `auto`) |
| `prefix` | no | Only inventory keys under this prefix, e.g. `images/` |
| `endpoint` | no | Service URL for S3-compatible storage. `http` is accepted only for localhost |
| `path_style` | no | `true` for `https://host/bucket/key` addressing. Default: `true` with `endpoint`, else `false` |
| `public_base_url` | no | Base for object URLs, e.g. your CDN origin. Defaults to the bucket URL |
| `auth` | no | `static` or `default`; inferred from whether access key credentials are set |
| `profile` | no | Shared config profile (`~/.aws/config`) for `default` auth |
| `page_size` | no | Listing page size, 1–1000 (default 1000) |

**Authentication** (pick one):

```bash
# AWS default credential chain (recommended on AWS): no secret stored anywhere in Vyom.
# Uses AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, a profile or SSO login, EKS IRSA or
# Pod Identity, or an ECS task or EC2 instance role.
./vyom provider add storage s3 --name prod --option bucket=my-media --option region=eu-west-1
./vyom provider add storage s3 --name prod --option bucket=my-media --option profile=media-readonly

# Static access key from environment variables (add session_token_env for temporary keys)
export VYOM_S3_KEY_ID='AKIA...' VYOM_S3_SECRET='...'
./vyom provider add storage s3 --name prod --option bucket=my-media --option region=eu-west-1 \
  --credential access_key_id_env=VYOM_S3_KEY_ID --credential secret_access_key_env=VYOM_S3_SECRET

# Cloudflare R2
./vyom provider add storage s3 --name r2 --option bucket=my-media --option region=auto \
  --option endpoint=https://<account-id>.r2.cloudflarestorage.com \
  --credential access_key_id_env=VYOM_R2_KEY_ID --credential secret_access_key_env=VYOM_R2_SECRET

# Local MinIO
./vyom provider add storage s3 --name local --option bucket=media --option endpoint=http://127.0.0.1:9000 \
  --credential access_key_id_env=MINIO_KEY --credential secret_access_key_env=MINIO_SECRET
```

A read-only IAM policy for scans:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::my-media"},
    {"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::my-media/*"}
  ]
}
```

To write optimized copies (`vyom optimize --apply`), also allow `s3:PutObject`, and
`s3:DeleteObject` to roll them back. Writes are create-only: Vyom checks that the key is absent
and sends `If-None-Match: *`. Rollback compares the ETag and sends `If-Match`. For services that
do not support conditional deletes, the delete follows the ETag check without a condition, and a
warning is logged.

**Limits to know**
- S3 listings carry no content type, so formats come from the key's extension. Extension-less
  keys (image IDs) are still matched to traffic, but count as unknown media and are not probed
  or optimized.
- Folder placeholder keys (ending in `/`, made by the S3 console) are skipped.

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

```bash
./vyom provider add cdn akamai --name prod \
  --option host=<akab-xxxx.luna.akamaiapis.net> --option cp_codes=<cp-code>[,<cp-code>...] \
  --credential client_token_env=VYOM_AKAMAI_CLIENT_TOKEN \
  --credential client_secret_env=VYOM_AKAMAI_CLIENT_SECRET \
  --credential access_token_env=VYOM_AKAMAI_ACCESS_TOKEN
./vyom provider traffic <provider-id> --from 2026-11-01 --to 2026-11-29
```

**Limits to know**
- URL reports return at most the **top 25,000 URLs** per window. When a window hits that cap, Vyom keeps what it got and marks the result partial; use shorter windows or split CP codes across providers.
- Data is kept for **92 days**, at day granularity.
- The API allows 120 requests per minute per account; Vyom retries 429 and 5xx responses with backoff.

## Amazon CloudFront

CloudFront has no API that reports traffic per URL, so Vyom reads the distribution's
**standard access logs** from the S3 bucket CloudFront delivers them to. It lists only the log
files for the hours of the scan window and adds up requests and `sc-bytes` per URL. Real-time
logs (Kinesis) are planned as a second source.

**Prerequisites**
- Standard logging turned on for each distribution, delivering to an S3 bucket (CloudFront
  console → distribution → *Logging*). Vyom reads the classic log format, and standard logging
  v2 to S3 in the W3C (plain text) format, as long as the file names are not partitioned
  into folders.
- A credential with `s3:ListBucket` and `s3:GetObject` on the log bucket (plus `kms:Decrypt`
  if the bucket uses SSE-KMS). It does not need any CloudFront permission.

| Option | Required | Meaning |
|---|---|---|
| `bucket` | yes | The log bucket. `name.s3.amazonaws.com`, as the console shows it, is accepted |
| `distribution_ids` | yes | Comma-separated distribution IDs, e.g. `E2QWRUHAPOMQZL` |
| `prefix` | no | The log prefix set on the distribution, used literally (include the trailing `/`) |
| `region` | with static keys | The log bucket's region. With the default chain it can come from `AWS_REGION` or the profile |
| `public_base_url` | no | Replaces scheme and host in every URL, e.g. `https://img.example.com` |
| `url_scheme` | no | Scheme of the URLs, `https` (default) or `http` |
| `auth` | no | `static` or `default`, as for the `s3` storage connector |
| `profile` | no | Shared config profile (`~/.aws/config`) for `default` auth |
| `concurrency` | no | Log files read at once, 1–64 (default 8) |
| `endpoint`, `path_style` | no | S3 service override, for testing against a local S3 |
| `source` | no | `s3` (default; the only source so far) |

```bash
# AWS default credential chain (recommended on AWS): no secret stored in Vyom.
./vyom provider add cdn cloudfront --name prod \
  --option bucket=my-cf-logs --option region=us-east-1 \
  --option prefix=cloudfront/ --option distribution_ids=E2QWRUHAPOMQZL

# Static access key from the environment
export VYOM_CF_KEY_ID=... VYOM_CF_SECRET=...
./vyom provider add cdn cloudfront --name prod \
  --option bucket=my-cf-logs --option region=us-east-1 --option distribution_ids=E2QWRUHAPOMQZL \
  --credential access_key_id_env=VYOM_CF_KEY_ID --credential secret_access_key_env=VYOM_CF_SECRET
./vyom provider traffic <provider-id> --from 2026-11-01 --to 2026-11-29
```

**How URLs are built.** Each URL is `https://<host><cs-uri-stem>`, where the host is the one
the viewer asked for (`x-host-header`, for example `img.example.com`), or the distribution's
`d…cloudfront.net` domain when that is empty. The query string is ignored, so every variant
of an image adds up to one URL. Set `public_base_url` when your storage knows the images under
another hostname.

**Limits to know**
- CloudFront delivers logs **up to an hour late**, sometimes more, so the last hour of a
  window that ends now may be incomplete.
- Data is kept as long as the log bucket keeps it; the finest granularity is one hour.
- A scan reads every log file in its window. On a busy distribution that is many files, so a
  long window takes a while; raise `concurrency` to read more files at once.
- A log file that cannot be read is skipped and the scan is marked partial.
