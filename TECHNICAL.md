# Technical reference

[Back to README](README.md) · [Installation](INSTALL.md)

## Additional commands

```sh
# Upload anything not yet pushed
slidecensus push --bucket wsi-archive --endpoint https://s3.vast.example.edu

# Preview uploads
slidecensus push --dry-run --bucket wsi-archive --endpoint https://s3.vast.example.edu

# Regenerate reports for a destination
slidecensus report --bucket wsi-archive --endpoint https://s3.vast.example.edu
```

Replace the example endpoint and bucket with your destination.

## Recorded metadata


- format
- size
- scanner vendor, model and serial
- dimensions and pyramid levels
- µm/pixel and magnification
- compression and acquisition date
- **SHA-256**, which is used to find duplicates and to address objects in the bucket

## Supported formats

| Format | Detected by | Scanner | Magnification |
|---|---|---|---|
| Aperio / Leica SVS (incl. GT450) | `ImageDescription` starts with `Aperio` | ScanScope ID, model | `AppMag`, `MPP` |
| Hamamatsu NDPI (incl. >4 GB) | NDPI private tags | Make/Model, serial tag | NDPI magnification tag |
| OME-TIFF | OME-XML in `ImageDescription` | `Microscope` element | `Objective@NominalMagnification`, `PhysicalSizeX` |
| DICOM WSI (Modality `SM`) | `DICM` preamble | Manufacturer, model, serial | `ObjectiveLensPower`, `PixelSpacing` |
| Generic pyramidal TIFF / BigTIFF | TIFF magic | Make/Model tags | estimated from resolution |
| Philips TIFF, Ventana BIF | Software tag / XMP | best effort | best effort |

Formats are identified by **content, not extension**. When a scanner doesn't
state magnification, it is estimated from µm/pixel (0.25 → 40x, 0.5 → 20x) and
flagged `magnification_estimated=true`. DICOM slides are multi-file: each file
is one row, and `dicom_series_uid` groups the files of one slide.

## Advanced flags

| Flag | Default | |
|---|---|---|
| `--report-only` | off | Scan and report; upload nothing |
| `--db` | `slidecensus.db` next to the binary | Inventory database. Keep it between runs |
| `--out` | `slidecensus-report/` next to the binary | Report directory |
| `--workers` | min(CPUs, 8) | Files hashed in parallel. Raise it for parallel filesystems such as VAST, GPFS or Lustre |
| `--ext` | `svs,ndpi,tif,tiff,dcm` | Extensions to consider |
| `--sniff-all` | off | Inspect every file. Finds extensionless DICOM, but is slower |
| `--exclude` | | Extra name globs to skip. `.snapshot`, `.zfs`, `._*` and similar are always skipped |
| `--rehash` | off | Re-hash files even if size and mtime are unchanged |
| `--prefix` | `wsi` | Object key prefix |
| `--public-url` | endpoint/bucket | Base for recorded URLs, e.g. a CDN or public gateway |
| `--path-style` | true | Path-style addressing (VAST/MinIO). Use `=false` for AWS virtual-host style |
| `--upload-workers` / `--part-concurrency` / `--part-size-mb` | 4 / 4 / 64 | Upload parallelism. Memory use ≈ product × part size |

## How it works

1. **Scan.** Walks the roots without following symlinks, and skips snapshot
   directories so slides aren't counted twice. It reads only each file's
   header for metadata, then streams the whole file through SHA-256. Results
   go to SQLite in batches.
2. **Incremental.** On a re-run, files whose size and mtime haven't changed
   are not re-hashed. Files that have disappeared are marked `missing`, but
   only after a complete scan: an interrupted or cancelled scan marks
   nothing. Files under a directory the scan can't read are kept, not marked
   missing, and the scan summary counts these paths as `unreadable`. A
   narrower rescan (`--ext svs`, extra `--exclude`) does not mark files
   outside its scope missing: only files no longer on disk are.
   Ctrl-C is safe: re-run the same command to resume.
3. **Push.** Each unique checksum is uploaded once, to
   `<prefix>/<sha[0:2]>/<sha256><ext>`. `<ext>` comes from the detected
   format, not the file name (`.svs`, `.ndpi`, `.ome.tiff`, `.dcm`, `.tiff`,
   `.bif`), so the same content named `.tif` and `.tiff` is one object.
   Content already uploaded under another extension is not uploaded again.
   Because keys are content-addressed,
   duplicates across labs collapse to one object, and re-runs skip anything
   already in the bucket. This check is local, then `HEAD` against the bucket.
   Upload records belong to an endpoint: the same bucket name on a different
   `--endpoint` is a separate destination. Records from before endpoint
   tracking are re-checked with one `HEAD` each, not re-uploaded.
   The bytes are re-hashed while they upload, and the upload is only
   completed if they match the scanned checksum. A file changed after the
   scan is never published: the upload is aborted and an error is recorded.
   Interrupted multipart uploads leave hidden parts; an
   `AbortIncompleteMultipartUpload` lifecycle rule on the bucket cleans them
   up. Objects carry
   `x-amz-meta-sha256` and `x-amz-meta-source-name`.
4. **Report.** Writes to `--out`. Ctrl-C writes partial reports before exiting. The `url`, `upload_error` and upload totals
   are for one destination: the one just pushed to, or `--endpoint` /
   `--bucket` for `report`. Without `--bucket`, any destination counts.
   - `inventory.csv` / `inventory.jsonl`: one row per file, with
     `duplicate_count` and the object `url`
   - `duplicates.csv`: every duplicate group, with reclaimable bytes
   - `summary.md`: totals and breakdowns by format, scanner and magnification

A file whose header can't be parsed is still hashed and pushed. It gets a
`warning` and format `unknown.<ext>`. A file that can't be read gets an
`error` and is not pushed.

## Development

```sh
make test     # go vet + go test -race
```

Tests build synthetic SVS, NDPI, OME-TIFF, BigTIFF and DICOM files. An
end-to-end test runs scan → push → rescan → report against an in-process fake
S3 server.
