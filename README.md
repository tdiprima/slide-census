# slide-census

**Find every whole-slide image, identify duplicate files, and archive unique files to object storage.**

## What it does

- Inventories slides across multiple lab storage locations.
- Records file size, format, scanner details, magnification and other image metadata.
- Identifies byte-for-byte duplicates using SHA-256 checksums.
- Uploads one copy of each unique file to VAST, AWS S3, MinIO or Ceph and records its URL.

## How to run it

Run from a machine that can access the lab storage. Install the binary first if needed (see [INSTALL.md](INSTALL.md)).

### 1. Inventory only — no uploads

```sh
slidecensus /mnt/pathology /mnt/labshare --report-only
```

Replace the example paths with your lab storage locations.

### 2. Inventory and upload

Configure S3 credentials (see [INSTALL.md](INSTALL.md)), then run:

```sh
slidecensus /mnt/pathology /mnt/labshare \
  --endpoint https://s3.vast.example.edu --bucket wsi-archive
```

Replace the example endpoint and bucket with your destination.

**Without `--report-only`, the tool scans and uploads.**

## Where to find results

Open `slidecensus-report/` next to the binary.

| File | What it tells you |
|---|---|
| `summary.md` | Start here: totals and breakdowns by format, scanner and magnification. |
| `duplicates.csv` | Duplicate groups and potentially reclaimable storage. |
| `inventory.csv` | Every inventoried file, its metadata and object URL when available. |
| `inventory.jsonl` | Machine-readable inventory. |

## Running it again

- Repeat the same command to update the inventory; unchanged files are not re-hashed and previously uploaded content is skipped for the same destination.
- Ctrl-C is safe. Partial reports are written; rerun to resume.
- Keep `slidecensus.db` next to the binary between runs.

Need more? [Installation and configuration](INSTALL.md) · [Technical reference](TECHNICAL.md)
