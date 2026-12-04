# How Vyom works

## Pipeline

```
Fetch CDN traffic → Fetch storage inventory → Correlate URLs to objects
  → Probe image dimensions → Score impact → Save → Report → (Optimize)
```

## Asset impact

Vyom **does not** use a simple size threshold. It scores each asset on:

- `current_delivered_bytes`: bytes served in the scan window
- `request_count`: how often the asset was requested
- `projected_optimized_size`: estimated size after policy-based optimization
- `potential_savings = current_delivered_bytes - projected_delivered_bytes`
- `priority_score`: weighted combination (default: 50% savings, 30% delivered bytes, 20% requests)

A 900 KB image requested 10 times → low priority.
A 900 KB image requested 5M times → **critical priority**.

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

1. Checks that the object still has the ETag the scan saw; a changed object is skipped.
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

Writing needs a credential that can create and delete objects: on Azure, SAS permissions `c`,
`w` and `d` or the **Storage Blob Data Contributor** role; on S3, `s3:PutObject` and
`s3:DeleteObject`. Scans keep working with read-only credentials.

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

## Safety and security

- **Dry run by default.** `vyom optimize` writes nothing unless `--apply` is passed.
- **Originals are never overwritten.** Copies get a new key and writes are create-only.
- **Every change is recorded.** Manifests hold hashes, quality metrics and ETags, and rollback
  deletes only copies that are unchanged.
- **No secrets in config, database or logs.** Credentials are read from environment variables
  named in the provider; tokens, signatures and SAS or pre-signed URLs are redacted from output.
- **Validated input and outbound URLs.** Provider endpoints are checked (HTTPS only, except
  localhost), and API input is validated at the boundary.
- **No shell-outs.** Images are decoded and encoded in Go.

To report a vulnerability, see [CONTRIBUTING.md](../CONTRIBUTING.md#reporting-a-security-issue).
