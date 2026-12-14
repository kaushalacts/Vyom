# Providers

Vyom pairs one CDN with one or more storage providers, in any combination.

| Kind | Supported types | Planned |
|---|---|---|
| CDN | `akamai`, `cloudfront`, `cloudflare` | Fastly |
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

## Cloudflare

Vyom reads Cloudflare traffic per URL from one of two sources, set with `source`:

- **`graphql`** (default): the [GraphQL Analytics API](https://developers.cloudflare.com/analytics/graphql-api/),
  dataset `httpRequestsAdaptiveGroups`, grouped by hostname and path. It needs one read-only
  API token and works on any plan that has the dataset. The figures are Cloudflare's estimates
  from sampled data, which is enough to rank the heaviest assets.
- **`logpush`**: HTTP request logs that a [Logpush](https://developers.cloudflare.com/logs/) job
  delivers to an R2 or S3 bucket. Counts are exact, but Logpush of the HTTP requests dataset
  needs an Enterprise plan.

Either way, each URL is `https://<hostname><path>`. The query string is ignored, so every
variant of an image adds up to one URL. Set `public_base_url` when your storage knows the
images under another hostname.

### GraphQL Analytics API

**Prerequisites**
- An API token (*My Profile → API Tokens → Create Token*) with **Zone → Analytics → Read** on
  the zones to scan. Vyom reads it from the environment variable named by `api_key_env`.
- Each zone's ID, shown on the zone's *Overview* page.

| Option | Required | Meaning |
|---|---|---|
| `zone_ids` | yes | Comma-separated zone IDs (32 hex digits) |
| `public_base_url` | no | Replaces scheme and host in every URL, e.g. `https://img.example.com` |
| `url_scheme` | no | Scheme of the URLs, `https` (default) or `http` |
| `api_url` | no | GraphQL endpoint override, for testing against a local fake |

```bash
export VYOM_CF_TOKEN=...
./vyom provider add cdn cloudflare --name prod \
  --option zone_ids=023e105f4ecef8ad9ca31a8372d0c353 \
  --credential api_key_env=VYOM_CF_TOKEN
./vyom provider traffic <provider-id> --from 2026-11-01 --to 2026-11-08
```

**Limits to know**
- Each zone's plan sets how far back data goes, how long a stretch one query can cover, and
  how many URLs one query returns. Vyom reads these limits from the API and queries the window
  in chunks that fit them. A window older than the plan allows is refused with the date it can
  start from.
- A query returns the URLs that served the most bytes, up to the plan's page size (10,000 at
  most). When a chunk fills a page, Vyom splits it in two and asks again, down to 15 minutes.
  If 15 minutes still fill a page, the heaviest URLs are kept and the scan is marked partial.
- Only requests from visitors are counted (`requestSource` = `eyeball`), not Cloudflare's
  own, such as Worker subrequests.
- The API allows 300 queries per 5 minutes; Vyom retries 429 and 5xx responses with backoff.

### Logpush to R2 or S3

**Prerequisites**
- A Logpush job for the **HTTP requests** dataset, delivering to an R2 or S3 bucket, with at
  least the fields `EdgeStartTimestamp`, `EdgeResponseBytes`, `ClientRequestHost` and
  `ClientRequestURI` (or `ClientRequestPath`). `EdgeResponseContentType` is used when present.
  Any timestamp format works.
- A destination path that ends in `{DATE}` (the default layout), so that Vyom lists only the
  days of the scan window. With a flat path, set `date_folders=false`.
- Read access to the bucket: an R2 API token with *Object Read* (it gives an access key ID and
  secret), or, for S3, `s3:ListBucket` and `s3:GetObject`.

| Option | Required | Meaning |
|---|---|---|
| `source` | yes | `logpush` |
| `bucket` | yes | The bucket Logpush delivers to |
| `r2_account_id` | for R2 | Your Cloudflare account ID; sets the R2 endpoint and region `auto` |
| `prefix` | no | The destination path before `{DATE}`, used literally (include the trailing `/`) |
| `date_folders` | no | `true` (default) when the path ends in `{DATE}`, `false` for a flat path |
| `region` | for S3 with static keys | The bucket's region |
| `public_base_url`, `url_scheme` | no | As for the GraphQL source |
| `auth`, `profile` | no | As for the `s3` storage connector |
| `concurrency` | no | Log files read at once, 1–64 (default 8) |
| `endpoint`, `path_style` | no | Another S3-compatible service, or a local one for testing |

```bash
# Logpush destination: r2://cf-logs/http_requests/{DATE}
export VYOM_R2_KEY_ID=... VYOM_R2_SECRET=...
./vyom provider add cdn cloudflare --name prod \
  --option source=logpush --option bucket=cf-logs --option prefix=http_requests/ \
  --option r2_account_id=<account ID> \
  --credential access_key_id_env=VYOM_R2_KEY_ID --credential secret_access_key_env=VYOM_R2_SECRET
```

**Limits to know**
- Logpush delivers batches a few minutes after the requests, so the last minutes of a window
  that ends now may be incomplete.
- Data is kept as long as the bucket keeps it.
- A scan reads every log file in its window; raise `concurrency` to read more files at once.
- Worker subrequests (`WorkerSubrequest` = true) are not counted. A file that cannot be read,
  or whose lines lack a required field, is skipped and the scan is marked partial; the
  message names the field to add to the job.
