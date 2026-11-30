# Offline demo

A self-contained Vyom demo that needs no cloud accounts, credentials or network. `fakecloud`
stands in for Akamai's Reporting API and an Azure Blob container, serving a deterministic
dataset. Vyom talks to it through its real connectors: Akamai requests are EdgeGrid-signed and
verified, blobs are listed, range-read and downloaded over HTTP.

```bash
demo/run.sh               # build, start the fake cloud, set Vyom up, run two scans (~20 s)
source demo/.work/env.sh  # this shell now uses the demo's vyom and credentials
```

`demo/run.sh stop` stops the fake cloud; `demo/run.sh start` restarts it (after a reboot) with
the same data. Everything lives in `demo/.work` (git-ignored) and listens on 127.0.0.1 only.
Requires Go 1.27+ and bash.

## The story

A retailer's CDN traffic doubled in a month, from 15 TB to about 29 TB. Nobody uploaded huge
images. A homepage "bestsellers" carousel launched, and its 40 product tiles, about 400 KB
each, are now requested millions of times. Bandwidth is size × requests, and neither the CDN
report nor the storage account sees both halves.

| | Size | Requests (month) | Delivered |
|---|---|---|---|
| `products/bestseller-01.jpg` (carousel tile) | 395 KB | 2,000,010 | 790 GB |
| `campaigns/2019/summer-lookbook-original.jpg` | 21.5 MB | 30 | 0.65 GB |

The dataset: 152 stored images (40 carousel tiles, 110 catalog images of which 8 are already
WebP, a PNG banner, the 21 MB original), 3 URLs whose objects were deleted, and pages, scripts
and fonts that are not media. Images are generated with photo-like texture, so they compress and
fail quality checks the way real photos do. The window dates move with today's date: the
carousel launched 30 days ago.

`go run ./demo/fakecloud -summary` prints these numbers without starting anything.

## Walkthrough

**1. Traffic doubled.** `demo/run.sh` ran two scans, the month before and the month after the
launch. The dashboard's Scans page (or `vyom report --scan <id>`) shows 15.00 TB and 28.70 TB.

**2. Joining CDN URLs to storage.**

```bash
vyom correlate --from <30 days ago> --to <today>
```

The CDN serves `img.shop.example/media/products/x.jpg`; the blob is `products/x.jpg`. No rule is
configured: Vyom learns the `/media` prefix from 151 URLs and prints it as YAML to pin. Three
URLs are unmatched with reason `no_object`: discontinued products the CDN still serves.

**3. What to fix first.**

```bash
vyom report
```

The carousel tiles rank at the top. The 21 MB original ranks last (`vyom report --limit 200`):
30 requests are below the policy's 1,000-request floor, so it is not worth touching despite its
size. Already-WebP images show `no action: already meets the policy`.

**4. Projected vs measured.**

```bash
vyom optimize --limit 15          # dry run: nothing is written
```

Each image is downloaded, re-encoded to WebP and compared with the original. The headline tile
goes from 395 KB to 168 KB (57%, SSIM 0.963, PSNR 33.3 dB), less than the 65% the scan projected
with built-in ratios. 4 of 15 are rejected by the quality gate: tiles 07 and 09 on SSIM (their
fine texture does not survive WebP at quality 80), two others on PSNR.

**5. Calibration.**

```bash
vyom calibrate                    # jpeg -> webp: built-in 0.350, measured 0.425
vyom scan                         # projected savings drop from 15.5 TB to 12.7 TB
```

**6. Dashboard.** `vyom serve`, then open http://127.0.0.1:8080 and sign in with the token in
`demo/.work/dashboard-token.txt`.

**Optional: write and roll back.** `vyom optimize --apply --limit 5` writes `.webp` copies to
the fake container (create-only, originals untouched); `vyom optimize rollback <job-id>` deletes
them.

## For a talk

- Run `demo/run.sh` on the day: the dates follow the clock, and setup takes about 20 seconds.
- Numbers above are from one machine. Image sizes are deterministic, but rerun the commands
  while rehearsing and quote what you see.
- Record a fallback video of the walkthrough.
